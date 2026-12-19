package rotator

// stats_test.go —— C4 统计出口测试族（T-C4-1..8，规格 §8.3 / 分册 04 §3；
// T-C4-5 的 cmd execute 层校验用例入既有 cmd/root_test.go 测试族）。
//
// 测试纪律同 backlog_test.go / delay_test.go（分册 05 §1、04 §3）：真实文件
// 系统 + 包级注入点（statsRename，镜像 ioCopy 模式），禁止 mock 文件系统；
// 新测试禁止 t.Skip（D5，双平台真绿）；禁止 Unix 权限/句柄语义假设；同包
// 测试串行（全仓零 t.Parallel）保证注入点替换窗口安全。时间场景用
// Config.Now 注入 + os.Chtimes 摆布 ModTime（DA-2）。
//
// Windows 句柄债归一（既有 SKIP6 债，非本测试族修复范围）：压缩"成功"后
// os.Remove(src) 因 src 句柄仍开而失败、src 残留且 compressStream 以该
// Remove 错误收尾计入 failed——压缩计数断言以 success+failed 总量口径表达
// （平台中立），需要"src 消失"作为前提的场景由测试侧显式删除归一
// （delay_test.go 同款处理）。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStatsFileValidation 钉住 T-C4-5/A18（规格 §6.1 M9a/M9b，分册 04 §2
// 步骤 2）：M9b 静态阶段基名三变体命中拒绝（含 .gz/.N 形态与 cronolog 基
// 名）；M9a New 阶段全槽位组合矩阵拒绝（stats 与 stats+".tmp" 均禁撞初始
// 日志路径 / Symlink 正式槽位 / Symlink+".tmp" 临时槽位）；合法路径零误报；
// 全部拒绝先于任何文件操作；错误统一 ErrInvalidConfig 包装（cmd 层
// exit(1)/恰一行/前缀恰一次由既有统一出口承担，execute 级断言入
// cmd/root_test.go TestStatsFileValidationExecute）。
func TestStatsFileValidation(t *testing.T) {
	t.Run("M9b-base-variant-collisions", func(t *testing.T) {
		// pattern 基名 glob 三变体：app-*-*-*.log / .gz / .[0-9]*——逐一命中拒绝。
		pattern := filepath.Join("logs", "app-%Y-%m-%d.log")
		cases := []struct {
			name  string
			stats string
		}{
			{"base-variant", filepath.Join("stats", "app-2026-01-02.log")},
			{"gz-variant", filepath.Join("stats", "app-2026-01-02.log.gz")},
			{"serial-variant", filepath.Join("stats", "app-2026-01-02.log.3")},
			{"serial-gz-combined", filepath.Join("stats", "app-2026-01-02.log.1.gz")},
			{"same-dir-collision", filepath.Join("logs", "app-2026-01-02.log")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := Config{Pattern: pattern, MaxSize: 1024, StatsFile: tc.stats}.Validate()
				require.Error(t, err, "M9b 必须无条件保守拒绝基名命中（规格 §6.1）")
				assert.True(t, errors.Is(err, ErrInvalidConfig),
					"error must wrap ErrInvalidConfig, got %v", err)
				assert.Contains(t, err.Error(), tc.stats,
					"消息必须附带 StatsFile 原值（M5 同款风格）")
				assert.NotContains(t, err.Error(), "\n", "stderr 恰一行契约")
			})
		}
	})

	t.Run("M9b-cronolog-base-name", func(t *testing.T) {
		// cronolog 形态：基名 access.log 全字面量（M6 前缀锚天然满足，
		// cleanup 未启用亦不触发）；stats 基名撞 access.log 三变体拒绝。
		pattern := filepath.Join("%Y", "%m", "%d", "access.log")
		for _, stats := range []string{
			filepath.Join("stats", "access.log"),
			filepath.Join("stats", "access.log.gz"),
			filepath.Join("stats", "access.log.7"),
		} {
			err := Config{Pattern: pattern, MaxSize: 1024, StatsFile: stats}.Validate()
			require.Error(t, err, "cronolog 基名碰撞必须拒绝：%s", stats)
			assert.True(t, errors.Is(err, ErrInvalidConfig))
		}
	})

	t.Run("M9b-legal-and-empty", func(t *testing.T) {
		// 合法基名零误报；StatsFile 空（禁用）恒通过（零成本零误报）。
		assert.NoError(t, Config{
			Pattern: filepath.Join("logs", "app-%Y-%m-%d.log"), MaxSize: 1024,
			StatsFile: filepath.Join("stats", "stats.json"),
		}.Validate())
		assert.NoError(t, Config{
			Pattern: filepath.Join("logs", "app-%Y-%m-%d.log"), MaxSize: 1024,
			StatsFile: filepath.Join("logs", "app-stats.json"),
		}.Validate(), "基名不命中任何归档变体即合法（同目录亦放行）")
		assert.NoError(t, Config{
			Pattern: filepath.Join("logs", "app-%Y-%m-%d.log"), MaxSize: 1024,
		}.Validate(), "StatsFile 空=禁用，不受 M9b 影响")
	})

	t.Run("M9a-slot-matrix", func(t *testing.T) {
		// M9a 全槽位组合矩阵（规格 §6.1：{stats, stats+.tmp} ×
		// {初始日志路径, Symlink 正式槽位, Symlink+.tmp 临时槽位} 两两禁撞；
		// 六项测试矩阵映射：①stats=日志路径 ②/⑥stats+.tmp=日志路径（反向）
		// ③stats=symlink ④stats+.tmp=symlink ⑤stats=symlink.tmp，
		// stats+.tmp=symlink+.tmp 与 ③ 字符串等价，白盒同列钉住）。
		dir := t.TempDir()
		logFile := filepath.Join(dir, "app.log")
		link := filepath.Join(dir, "current.log")
		cases := []struct {
			name        string
			pattern     string
			symlink     string
			stats       string
			wantErr     bool
			errFragment string
		}{
			{"stats-eq-log", logFile, "", logFile, true, "log file path"},
			{"stats-tmp-eq-log", filepath.Join(dir, "app2.tmp"), "", filepath.Join(dir, "app2"), true, "temp slot collides"},
			{"stats-eq-symlink", logFile, link, link, true, "symlink"},
			{"stats-tmp-eq-symlink", logFile, filepath.Join(dir, "link2.tmp"), filepath.Join(dir, "link2"), true, "temp slot collides"},
			{"stats-eq-symlink-tmp", logFile, link, link + ".tmp", true, "symlink temp slot"},
			{"legal-distinct", logFile, link, filepath.Join(dir, "stats.json"), false, ""},
			{"legal-no-symlink", logFile, "", filepath.Join(dir, "stats.json"), false, ""},
			{"empty-stats-skips", logFile, link, "", false, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := checkStatsFileDistinct(tc.stats, tc.pattern, tc.symlink)
				if !tc.wantErr {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrInvalidConfig),
					"error must wrap ErrInvalidConfig, got %v", err)
				assert.Contains(t, err.Error(), tc.errFragment)
				assert.NotContains(t, err.Error(), "\n", "stderr 恰一行契约")
			})
		}
		// 绝对化（Clean/Abs）等价类：dir/sub/../app.log == dir/app.log
		// （镜像 checkSymlinkDistinct 绝对化比较模式）。
		assert.Error(t, checkStatsFileDistinct(
			filepath.Join(dir, "sub", "..", "app.log"), logFile, ""))
		// stats+.tmp == symlink+.tmp 与 stats == symlink 字符串等价（矩阵冗余项）。
		assert.Error(t, checkStatsFileDistinct(link, logFile, link))
	})

	t.Run("M9a-new-rejects-before-file-ops", func(t *testing.T) {
		// New 端到端：M9a 拒绝先于任何文件操作（MkdirAll/OpenFile），目录
		// 仅剩 symlink 之外零残留。归因纯化说明：stats==初始日志路径的碰撞
		// 恒先被 M9b 静态拦截（任何渲染名都命中自身 pattern 的基础 glob），
		// M9a 的独有判定面 = symlink 槽位碰撞与 stats+".tmp"==日志路径
		// （时间推移形态），e2e 用 symlink 槽位钉住 M9a 本体。
		dir := t.TempDir()
		link := filepath.Join(dir, "current.log")
		_, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   1024,
			Symlink:   link,
			StatsFile: link, // stats == Symlink 正式槽位（M9b 不覆盖，M9a 独有面）
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidConfig),
			"error must wrap ErrInvalidConfig, got %v", err)
		assert.Contains(t, err.Error(), "symlink")
		// stats+".tmp" == 初始日志路径（M3a 反向镜像形态，M9b 不覆盖：
		// 基名 "app2" 不命中 "app2.tmp" 的三变体）。
		dir2 := t.TempDir()
		_, err = New(Config{
			Pattern:   filepath.Join(dir2, "app2.tmp"),
			MaxSize:   1024,
			StatsFile: filepath.Join(dir2, "app2"),
		})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidConfig),
			"error must wrap ErrInvalidConfig, got %v", err)
		for _, d := range []string{dir, dir2} {
			entries, readErr := os.ReadDir(d)
			require.NoError(t, readErr)
			assert.Empty(t, entries, "M9a must reject before any file is created")
		}
	})

	t.Run("M9a-new-accepts-legal-and-creates-no-stats-file", func(t *testing.T) {
		// 合法组合通过 New；stats 文件首事件前不存在（规格 §6.2 契约：
		// 禁止启动写，消费者必须容忍文件缺失）。
		dir := t.TempDir()
		stats := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   1024,
			Symlink:   filepath.Join(dir, "current.log"),
			StatsFile: stats,
		})
		require.NoError(t, err)
		defer r.Close()
		assert.NoFileExists(t, stats, "启动时禁止写 stats 文件（D4 事件模型）")
		assert.NoFileExists(t, stats+symlinkTmpSuffix)
		// 写入不触发切分 → 无事件 → 仍不存在。
		_, err = r.Write([]byte("hello"))
		require.NoError(t, err)
		assert.NoFileExists(t, stats, "首事件前 stats 文件必须不存在")
	})
}

// statsCounters 白盒读取 mu 保护的三个普通 int64 计数器（bytesWritten/
// rotations/compressPending，04 §1 分工表 mu 侧）。
func statsCounters(r *Rotator) (bytesWritten, rotations, pending int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytesWritten, r.rotations, r.compressPending
}

// TestStatsCounterSemantics 钉住 T-C4-7/A20（规格 §6.3 计数口径）：
// 全部计数器为进程生命周期累计、重启归零、禁止持久化（P10）；
// bytesWritten 为进程累计（禁止复用每切分归零的 r.size）；
// compressPending 为最近一次统一扫描的快照值（S7：两次扫描之间不随
// 压缩完成更新，压缩事件携带上次扫描值）；skip-if-busy 不是压缩尝试
// （不计 failed）；openCompressPair 失败计 1 次 failed（与 M1 账本同点）。
// 压缩计数断言以 success+failed 总量口径表达（Windows 句柄债归一，
// 见文件头注释）。
func TestStatsCounterSemantics(t *testing.T) {
	t.Run("accumulate-and-restart-zeroes", func(t *testing.T) {
		dir := t.TempDir()
		cfg := Config{
			Pattern: filepath.Join(dir, "app.log"),
			MaxSize: 10,
			Now:     func() time.Time { return cleanupNow },
		}
		r1, err := New(cfg)
		require.NoError(t, err)
		// 单次 25B 写入：MaxSize=10、ByteAlign=false → 字节精确 2 次切分。
		n, err := r1.Write([]byte("0123456789012345678901234"))
		require.NoError(t, err)
		require.Equal(t, 25, n)
		bw, rots, _ := statsCounters(r1)
		assert.EqualValues(t, 25, bw, "bytesWritten = 进程累计成功接受字节（含缓冲中）")
		assert.EqualValues(t, 2, rots, "rotations = 完成的切分次数")
		r1.mu.Lock()
		size := r1.size
		r1.mu.Unlock()
		assert.EqualValues(t, 5, size, "r.size 每切分归零——与 bytesWritten 累计口径必须分离")
		require.NoError(t, r1.Close())

		// "重启"（同目录新实例）：计数器归零（进程生命周期口径，无持久化）。
		r2, err := New(cfg)
		require.NoError(t, err)
		defer r2.Close()
		bw, rots, pend := statsCounters(r2)
		assert.Zero(t, bw, "重启归零：bytesWritten")
		assert.Zero(t, rots, "重启归零：rotations")
		assert.Zero(t, pend, "重启归零：compressPending")
		assert.Zero(t, r2.compressSuccess.Load(), "重启归零：compressSuccess")
		assert.Zero(t, r2.compressFailed.Load(), "重启归零：compressFailed")
		_, err = r2.Write([]byte("abcde"))
		require.NoError(t, err)
		bw, _, _ = statsCounters(r2)
		assert.EqualValues(t, 5, bw, "新实例仅累计自身写入")
	})

	t.Run("pending-is-last-scan-snapshot", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:       filepath.Join(dir, "app-%Y-%m-%d.log"),
			MaxSize:       10,
			Compress:      true,
			CompressDelay: true, // 抑制直压，补压路径独占（断言归因纯化）
			Now:           func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		// 预置 3 个未压缩积压归档（mtime 递减；注入时钟早于真实 mtime →
		// 新归档被 DA-2 钳为 cleanupNow 恒为全序末元素，delay_test 同款）。
		seeds := make([]string, 3)
		for i := range seeds {
			seeds[i] = filepath.Join(dir, fmt.Sprintf("app-2020-1-%d.log", i+1))
			backlogTouch(t, seeds[i], cleanupNow.Add(-time.Duration(3-i)*time.Hour))
		}

		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)
		rotateOnce(t, r, "x") // 扫描 1：pending=3（延迟排除刚切分归档），发起 seed[0] 补压
		r.compressWg.Wait()

		_, _, pend := statsCounters(r)
		assert.EqualValues(t, 3, pend, "扫描 1 快照值 = 3 个候选")
		total := r.compressSuccess.Load() + r.compressFailed.Load()
		assert.EqualValues(t, 1, total, "恰一次压缩尝试完成（success+failed 平台中立口径）")

		// 压缩完成不更新 pending（S7 快照语义：两次扫描之间不更新，
		// 压缩事件携带上次扫描值）。
		_, _, pend = statsCounters(r)
		assert.EqualValues(t, 3, pend, "pending 为最近扫描值，禁止随压缩完成递减")

		// Windows 句柄债归一（delay_test 同款）：压缩"成功"后 src 可能残留。
		if err := os.Remove(seeds[0]); err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		require.FileExists(t, seeds[0]+gzSuffix)

		// 扫描 2（白盒直调 maintainArchives，backlog_test 同款先例）：
		// 幸存者 = seed[1]、seed[2]、扫描 1 的延迟中归档（本轮仍最新被排除）、
		// seed[0].gz（非候选）→ pending 重算 = 2。
		r.mu.Lock()
		r.maintainArchives()
		r.mu.Unlock()
		r.compressWg.Wait()
		_, _, pend = statsCounters(r)
		assert.EqualValues(t, 2, pend, "扫描 2 重算 pending（每扫描重算，S7）")
		total = r.compressSuccess.Load() + r.compressFailed.Load()
		assert.EqualValues(t, 2, total)
		if err := os.Remove(seeds[1]); err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	})

	t.Run("failed-counts-sync-open-failure-and-skip-is-not-attempt", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern: filepath.Join(dir, "app.log"),
			MaxSize: 1024,
			Now:     func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()

		// openCompressPair 失败（同步分支，持 mu 上下文）计 1 次 failed。
		missing := filepath.Join(dir, "nonexistent.log")
		compressAsyncUnderLock(t, r, missing)
		assert.EqualValues(t, 1, r.compressFailed.Load(), "openCompressPair 失败计 1 次 failed")
		assert.Zero(t, r.compressSuccess.Load())

		// skip-if-busy 不是压缩尝试：不计 failed、不计 success。
		r.compressBusy.Store(true)
		compressAsyncUnderLock(t, r, missing)
		r.compressBusy.Store(false)
		assert.EqualValues(t, 1, r.compressFailed.Load(), "skip-if-busy 禁止计入 failed")
		assert.Zero(t, r.compressSuccess.Load())
	})
}
