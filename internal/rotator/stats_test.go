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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

// statsJSONFieldOrder 钉住 JSON v1 的 8 字段输出序（statsSnapshot 声明序即
// json.Marshal 输出序，规格 §6.3；字段只追加不改名不改语义不删除，§6.6）。
var statsJSONFieldOrder = []string{
	"version", "timestamp", "bytes_written", "rotations",
	"compress_success", "compress_failed", "compress_pending", "current_file",
}

// assertStatsKeyOrder 以 json.Decoder Token 流钉住字段序与"恰 8 字段"
// （禁止未列出的字段，规格 §6.3 字段集纪律）。
func assertStatsKeyOrder(t *testing.T, data []byte) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), tok)
	for _, want := range statsJSONFieldOrder {
		tok, err = dec.Token()
		require.NoError(t, err, "key %s missing", want)
		key, ok := tok.(string)
		require.True(t, ok, "expected key token, got %v", tok)
		require.Equal(t, want, key, "字段序必须与规格 §6.3 声明序一致")
		var v any
		require.NoError(t, dec.Decode(&v), "value for %s", want)
	}
	tok, err = dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('}'), tok, "8 字段最小集之外禁止任何字段")
	_, err = dec.Token()
	require.ErrorIs(t, err, io.EOF, "顶层对象后禁止尾随内容")
}

// assertStatsTypes 钉住 8 字段 JSON 类型（version/counters=number、
// timestamp/current_file=string，规格 §6.3 字段表）。
func assertStatsTypes(t *testing.T, data []byte) {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	require.Len(t, m, 8)
	v, ok := m["version"].(float64)
	require.True(t, ok, "version must be a JSON number")
	require.EqualValues(t, statsVersion, v, "本版契约 version=1")
	_, ok = m["timestamp"].(string)
	require.True(t, ok, "timestamp must be a JSON string")
	for _, k := range []string{"bytes_written", "rotations", "compress_success", "compress_failed", "compress_pending"} {
		n, ok := m[k].(float64)
		require.Truef(t, ok, "%s must be a JSON number", k)
		require.GreaterOrEqualf(t, n, float64(0), "%s must be >= 0", k)
	}
	_, ok = m["current_file"].(string)
	require.True(t, ok, "current_file must be a JSON string")
}

// statsFixedNow 是 C4 测试族的注入时钟：.5s 小数秒同时钉住 RFC3339 秒精度
// 截断语义（快照 timestamp 恒为 :00 秒）。
var statsFixedNow = time.Date(2026, 12, 19, 8, 30, 0, 500000000, time.UTC)

func statsFixedClock() func() time.Time {
	return func() time.Time { return statsFixedNow }
}

// TestStatsEventWrite 钉住 T-C4-1/A14（规格 §6.2/§6.3，分册 04 §2 步骤 4/5）：
// 仅两类事件触发快照写（切分完成/压缩尝试完成）；首事件前文件不存在；事件后
// 文件存在、合法 JSON、8 字段齐全类型正确、字段序 golden 钉住、version=1、
// timestamp 为 UTC RFC3339 秒精度（与 --local-time 无关）；一次 Write 内多
// 事件合并为一份快照（最新值胜出，§6.4）；json.Marshal 输出逐字节 golden
// （含 Windows 反斜杠路径转义——current_file 为任意用户路径）。
func TestStatsEventWrite(t *testing.T) {
	t.Run("rotate-event-writes-8-field-json", func(t *testing.T) {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		// 首事件前文件不存在（New 与普通写入均非事件，D4 禁止启动写）。
		assert.NoFileExists(t, statsPath)
		_, err = r.Write([]byte("abc"))
		require.NoError(t, err)
		r.statsWg.Wait()
		assert.NoFileExists(t, statsPath, "非事件写入禁止触发快照写")

		// 切分事件：RotateFlag 驱动一次真实 rotate。
		rotateOnce(t, r, "x")
		r.statsWg.Wait() // Add(1) 在 Write 解锁前完成（注册协议），Wait 覆盖本次派发

		data := readFile(t, statsPath)
		assertStatsKeyOrder(t, data)
		assertStatsTypes(t, data)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap))
		assert.EqualValues(t, statsVersion, snap.Version)
		assert.EqualValues(t, 1, snap.Rotations)
		assert.EqualValues(t, 4, snap.BytesWritten, `"abc"+"x" 累计`)
		assert.Zero(t, snap.CompressSuccess)
		assert.Zero(t, snap.CompressFailed)
		assert.Zero(t, snap.CompressPending)
		r.mu.Lock()
		wantPath := filepath.Clean(r.path)
		r.mu.Unlock()
		assert.Equal(t, wantPath, snap.CurrentFile, "current_file = 快照时刻活跃文件路径（Clean 后）")
		assert.Contains(t, string(data), `"timestamp":"2026-12-19T08:30:00Z"`,
			"timestamp 必须为 UTC RFC3339 秒精度（.5s 截断钉住）")
		assert.NoFileExists(t, statsPath+symlinkTmpSuffix, "原子写不得残留 .tmp")
	})

	t.Run("multi-rotation-single-write-merges-latest-wins", func(t *testing.T) {
		// 一次 Write 跨 2 次切分 → 锁内标记合并为一份快照（最新值胜出，
		// 规格 §6.4 允许丢弃中间快照）。
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		n, err := r.Write([]byte("0123456789012345678901234")) // 25B → 2 次切分
		require.NoError(t, err)
		require.Equal(t, 25, n)
		r.statsWg.Wait()

		data := readFile(t, statsPath)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap))
		assert.EqualValues(t, 2, snap.Rotations, "合并快照携带最新计数（非中间值）")
		assert.EqualValues(t, 25, snap.BytesWritten)
	})

	t.Run("compress-completion-event", func(t *testing.T) {
		// 压缩尝试完成事件（成功或失败均派发；计数断言用 success+failed
		// 总量口径——Windows 句柄债下 Remove(src) 失败计入 failed，见文件头）。
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   1024,
			Compress:  true,
			StatsFile: statsPath,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		victim := filepath.Join(dir, "victim.log")
		require.NoError(t, os.WriteFile(victim, []byte("compress me\n"), filePerm))
		compressAsyncUnderLock(t, r, victim) // 真实压缩 goroutine（openCompressPair 成功路径）
		r.compressWg.Wait()                  // 压缩 goroutine 退出前已完成 statsWg.Add(1)（注册协议）
		r.statsWg.Wait()

		data := readFile(t, statsPath)
		assertStatsKeyOrder(t, data)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap))
		assert.EqualValues(t, 1, snap.CompressSuccess+snap.CompressFailed,
			"压缩完成事件必须携带本次尝试计数")
		assert.EqualValues(t, 0, snap.Rotations)
	})

	t.Run("local-time-still-utc", func(t *testing.T) {
		// timestamp 与 --local-time 无关，禁止本地时区（规格 §6.3）。
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		zone := time.FixedZone("UTC+3", 3*3600)
		local := time.Date(2026, 12, 19, 11, 30, 0, 500000000, zone) // == 08:30:00.5 UTC
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			LocalTime: true,
			StatsFile: statsPath,
			Now:       func() time.Time { return local },
		})
		require.NoError(t, err)
		defer r.Close()

		rotateOnce(t, r, "x")
		r.statsWg.Wait()
		data := readFile(t, statsPath)
		assert.Contains(t, string(data), `"timestamp":"2026-12-19T08:30:00Z"`,
			"LocalTime=true 时 timestamp 仍必须为 UTC")
	})

	t.Run("golden-marshal-byte-exact", func(t *testing.T) {
		// json.Marshal 输出逐字节 golden（字段序=声明序；示例值仅演示，
		// 契约以规格 §6.3 字段表为准，draft-2 B6）。
		snap := statsSnapshot{
			Version:         statsVersion,
			Timestamp:       time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC),
			BytesWritten:    104857600,
			Rotations:       12,
			CompressSuccess: 11,
			CompressFailed:  1,
			CompressPending: 2,
			CurrentFile:     "/var/log/myapp/app-2026-12-19T08.log",
		}
		data, err := json.Marshal(snap)
		require.NoError(t, err)
		assert.Equal(t,
			`{"version":1,"timestamp":"2026-12-19T08:30:00Z","bytes_written":104857600,"rotations":12,"compress_success":11,"compress_failed":1,"compress_pending":2,"current_file":"/var/log/myapp/app-2026-12-19T08.log"}`,
			string(data))
		// Windows 反斜杠路径转义 golden（current_file 为任意用户路径，
		// 分册 04 §4 升级路径的正确性风险最高点，v1 同样钉住）。
		snap.CurrentFile = `C:\logs\app.log`
		data, err = json.Marshal(snap)
		require.NoError(t, err)
		assert.Contains(t, string(data), `"current_file":"C:\\logs\\app.log"`)
	})
}

// TestStatsCriticalSectionAndCloseRace 钉住 T-C4-8/G4/H7（分册 04 §2 步骤 4）：
// Close × 并发 Write × 压缩完成的竞态压测（-race 轮 Unix 归 T-M3-7，本测试
// 为 race-clean 设计：全部共享状态经 mu/atomic，无裸共享变量）；任意时刻
// stats 文件缺失或完整可解析（禁止半截 JSON）；Close 返回后无 .tmp 泄漏、
// goroutine 回基线（泄漏断言）。临界区"无逃逸/无 IO"的 -gcflags=-m 逃逸结论
// 属构建期检视项（评审清单，随 Task Result 归档），非运行期断言。
func TestStatsCriticalSectionAndCloseRace(t *testing.T) {
	const (
		writers    = 3
		perWriter  = 20
		iterations = 4
	)
	base := runtime.NumGoroutine()
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz\n") // 37B
	for it := 0; it < iterations; it++ {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   200, // ≈每 6 次 Write 一切分（切分事件与压缩事件并发交织）
			Compress:  true,
			StatsFile: statsPath,
			Now:       func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)

		var wg sync.WaitGroup
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < perWriter; i++ {
					if _, werr := r.Write(payload); werr != nil {
						if !errors.Is(werr, errClosed) {
							t.Errorf("并发 Write 意外错误：%v", werr)
						}
						return // Close 并发置 closed 后的 errClosed 属契约行为
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond) // 让写入先行，制造 Close×Write×压缩交错
			if cerr := r.Close(); cerr != nil {
				t.Errorf("并发 Close 意外错误：%v", cerr)
			}
		}()
		wg.Wait()
		require.NoError(t, r.Close(), "重复 Close 幂等且兜底收敛 compressWg/statsWg")
		// 收敛观察窗（白盒）：T-M3-5 将 statsWg.Wait 接入 Close 本体之前，
		// 测试侧显式收敛在途快照写（delay_test 的 compressWg.Wait 收敛窗
		// 同款先例）；T-M3-5 接入后本行为幂等 no-op（T-C4-6 钉住 Close
		// 本体等待语义），断言面不变。
		r.statsWg.Wait()

		assert.NoFileExists(t, statsPath+symlinkTmpSuffix,
			"迭代 %d：Close 等待覆盖全部在途快照写，禁止 .tmp 泄漏", it)
		if data, rerr := os.ReadFile(statsPath); rerr == nil {
			require.NoError(t, json.Unmarshal(data, &statsSnapshot{}),
				"迭代 %d：任意时刻 stats 文件必须完整可解析：%s", it, data)
			assertStatsKeyOrder(t, data)
		} else {
			require.True(t, os.IsNotExist(rerr), "迭代 %d：读取失败必须仅为文件不存在：%v", it, rerr)
		}
	}
	// goroutine 泄漏断言：心跳 flusher/压缩/stats 写全部收敛回基线。
	// 轮询在测试 goroutine 内联执行（禁用 testify Eventually——其条件函数
	// 在临时 goroutine 中运行，NumGoroutine 自增恒不满足 <=base）。
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), base,
		"goroutine 泄漏：base=%d now=%d", base, runtime.NumGoroutine())
}

// TestStatsAtomicConcurrentRead 钉住 T-C4-2/A15（规格 §6.5，分册 04 §2
// 步骤 5）：".tmp"+Rename 原子替换下，并发读者任意时刻读到的内容必须完整
// 可解析（8 字段 JSON），禁止半截/截断形态。读取错误本身可容忍（文件尚
// 不存在 = 首事件前契约；Windows 读者持句柄致替换/打开失败 = 共享违例，
// 按降级语义处理，禁止视为致命）——断言面仅为"成功读到的字节必完整"。
// 真实文件系统构造，禁止 mock。
func TestStatsAtomicConcurrentRead(t *testing.T) {
	dir := t.TempDir()
	statsPath := filepath.Join(dir, "stats.json")
	r, err := New(Config{
		Pattern:   filepath.Join(dir, "app.log"),
		MaxSize:   10, // 每次 12B 写入即切分 → 高频事件流
		StatsFile: statsPath,
		Now:       statsFixedClock(),
	})
	require.NoError(t, err)

	stop := make(chan struct{})
	var readers sync.WaitGroup
	var okReads, badReads atomic.Int32
	for i := 0; i < 2; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, rerr := os.ReadFile(statsPath)
				if rerr != nil {
					continue // 文件未产生/共享违例：容忍（契约内）
				}
				var snap statsSnapshot
				if uerr := json.Unmarshal(data, &snap); uerr != nil {
					badReads.Add(1)
					t.Errorf("并发读者读到半截 JSON（禁止）：%q: %v", data, uerr)
					return
				}
				if snap.Version != statsVersion {
					badReads.Add(1)
					t.Errorf("并发读者读到损坏内容：%q", data)
					return
				}
				okReads.Add(1)
			}
		}()
	}

	payload := []byte("0123456789ab\n") // 13B > MaxSize → 每写必切分
	for k := 0; k < 40; k++ {
		_, err = r.Write(payload)
		require.NoError(t, err)
	}
	r.statsWg.Wait()
	close(stop)
	readers.Wait()

	// 末份快照断言用排空后的确定性收尾事件钉住：并发窗口内末事件可被
	// skip-if-busy 丢弃（§6.4 明确不保证快照间单调连续，"最新胜出"指在途
	// 新快照覆盖旧值、非"最后事件必写出"）；排空后单线程派发无竞争。
	rotateOnce(t, r, "z") // 收尾确定性事件
	r.statsWg.Wait()
	_, wantRotations, _ := statsCounters(r) // 白盒当前值 = 末快照应携带的最新计数
	require.NoError(t, r.Close())

	assert.Zero(t, badReads.Load(), "禁止任何半截解析")
	assert.Greater(t, okReads.Load(), int32(0), "读者必须真实观察到完整快照（防 vacuous）")
	assert.NoFileExists(t, statsPath+symlinkTmpSuffix, "收敛后禁止 .tmp 残留")
	data := readFile(t, statsPath)
	var final statsSnapshot
	require.NoError(t, json.Unmarshal(data, &final))
	assert.EqualValues(t, wantRotations, final.Rotations, "排空后的末事件快照 = 最新计数")
	assert.Greater(t, final.Rotations, int64(0))
}

// statsWarnLines 过滤 stats 失败降级警告行（Verbose=true 同时输出切分事件
// 等既有合法 verbose 行——§6.5 的"恰一行、前缀恰一次"契约作用于 stats
// 警告行自身，与 M1 §4.5 格式契约同口径）。
func statsWarnLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, MsgPrefix+"stats write ") {
			lines = append(lines, l)
		}
	}
	return lines
}

// TestStatsFailureDegrade 钉住 T-C4-3/A16（规格 §6.5 第 3/6 条）：坏目录 /
// tmp 槽被占 / statsRename 注入失败三形态下——主写入路径继续、退出码不变
// （库层等价面：Write/Close 均返回 nil）、verbose 恰一行且前缀恰一次、
// 格式字面 "rotatelogs: stats write <path>: <err>"、.tmp 无残留（best-effort
// 清理）、仅 -v 门控（Verbose=false 时 stderr 零输出）、无重试账本——下一
// 事件自然重试。真实文件系统构造 + statsRename 包级注入点（镜像 ioCopy
// 模式），禁止 mock 文件系统。
func TestStatsFailureDegrade(t *testing.T) {
	t.Run("bad-dir-silent-without-verbose", func(t *testing.T) {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "missing-sub", "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath, // New 不为 stats 建父目录（M9 仅碰撞校验）
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		out := captureStderr(t, func() {
			rotateOnce(t, r, "x")
			r.statsWg.Wait() // 收敛窗口：警告源在窗口内完成
		})
		assert.Empty(t, out, "降级警告仅 -v 门控（Verbose=false → stderr 零输出）")
		assert.NoFileExists(t, statsPath)
		// 主路径继续 + 退出码不变（库层等价面）。
		_, err = r.Write([]byte("more"))
		require.NoError(t, err)
		require.NoError(t, r.Close())
	})

	t.Run("tmp-slot-occupied-by-dir", func(t *testing.T) {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		tmpSlot := statsPath + symlinkTmpSuffix
		require.NoError(t, os.Mkdir(tmpSlot, dirPerm)) // tmp 槽被目录占用（真实文件系统构造）
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Verbose:   true,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		out := captureStderr(t, func() {
			rotateOnce(t, r, "x")
			r.statsWg.Wait()
		})
		warns := statsWarnLines(out)
		require.Len(t, warns, 1, "stats 降级警告恰一行：%q", out)
		assert.Equal(t, 1, strings.Count(warns[0], MsgPrefix), "前缀恰一次：%q", warns[0])
		assert.True(t, strings.HasPrefix(warns[0], MsgPrefix+"stats write "+statsPath+": "),
			"格式字面契约 §6.5：%q", warns[0])
		assert.NoFileExists(t, statsPath, "失败降级禁止产出 stats 文件")
		assert.NoFileExists(t, tmpSlot, ".tmp 无残留（best-effort 清理覆盖占用物——tmp 槽为本工具专属暂存位）")
		_, err = r.Write([]byte("more"))
		require.NoError(t, err, "主路径继续")
	})

	t.Run("rename-injected-failure-degrades-and-retries", func(t *testing.T) {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Verbose:   true,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)
		defer r.Close()

		injected := errors.New("injected rename failure")
		var calls atomic.Int32
		oldRename := statsRename
		statsRename = func(o, n string) error { calls.Add(1); return injected }
		out := captureStderr(t, func() {
			rotateOnce(t, r, "x")
			r.statsWg.Wait() // swap→触发→收敛→restore：窗口内无并发读（同包串行纪律）
		})
		statsRename = oldRename

		assert.EqualValues(t, 1, calls.Load(), "注入点必须位于原子替换环节")
		warns := statsWarnLines(out)
		require.Len(t, warns, 1, "stats 降级警告恰一行：%q", out)
		assert.Equal(t, 1, strings.Count(warns[0], MsgPrefix), "前缀恰一次：%q", warns[0])
		assert.True(t, strings.HasPrefix(warns[0], MsgPrefix+"stats write "+statsPath+": "),
			"格式字面契约 §6.5：%q", warns[0])
		assert.Contains(t, warns[0], "injected rename failure", "<err> 为底层错误文本")
		assert.NoFileExists(t, statsPath)
		assert.NoFileExists(t, statsPath+symlinkTmpSuffix, "rename 失败必须 best-effort 清 .tmp 残留")

		// 主路径继续 + 无重试账本、下一事件自然重试（注入已恢复）。
		_, err = r.Write([]byte("more"))
		require.NoError(t, err)
		rotateOnce(t, r, "y")
		r.statsWg.Wait()
		data := readFile(t, statsPath)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap), "重试后必须恢复完整快照")
		assert.EqualValues(t, statsVersion, snap.Version)
		require.NoError(t, r.Close(), "退出码不变（Close nil）")
	})
}

// TestStatsSkipBusyAndClose 钉住 T-C4-6/A19（规格 §6.5 第 1/4 条，分册 04
// §2 步骤 6）：skip-if-busy——慢写注入下 busy 期间的事件全部跳过且不排队
// （在途 ≤1、无 channel/队列结构 P4/G4，被跳过快照允许丢弃 §6.4）；Close
// 等待在途快照写完成后才返回（statsWg.Wait 追加于 compressWg.Wait 之后，
// 顺序依据 draft-3 F4）；无 .tmp 泄漏；重复 Close 幂等；goroutine 泄漏断言
// 回基线。慢写注入 = statsRename 替换（同包串行纪律，swap 窗口经
// statsWg.Wait/Close 收敛后 restore）。
func TestStatsSkipBusyAndClose(t *testing.T) {
	t.Run("skip-if-busy-no-queue", func(t *testing.T) {
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)

		release := make(chan struct{})
		var calls atomic.Int32
		oldRename := statsRename
		defer func() { statsRename = oldRename }()
		statsRename = func(o, n string) error {
			calls.Add(1)
			<-release
			return oldRename(o, n)
		}

		rotateOnce(t, r, "x") // 事件 1：CAS 成功（Write 返回前 busy=true），goroutine 阻塞在注入点
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		require.EqualValues(t, 1, calls.Load(), "事件 1 的写 goroutine 必须已进入注入点")

		// busy 期间 5 个切分事件：全部 CAS 失败 → 跳过（Add/Done 即时配对）。
		for k := 0; k < 5; k++ {
			rotateOnce(t, r, "y")
		}
		assert.EqualValues(t, 1, calls.Load(),
			"busy 期间事件全部跳过：仍恰 1 份在途写（skip-if-busy，无排队）")

		close(release)
		r.statsWg.Wait() // 事件 1 写完成 + 被跳过事件的 Add/Done 已配对收敛
		assert.EqualValues(t, 1, calls.Load(), "释放后禁止补写（无队列结构，P4）")

		data := readFile(t, statsPath)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap))
		assert.EqualValues(t, 1, snap.Rotations,
			"文件内容 = 事件 1 快照；被跳过的 5 份快照丢弃（§6.4 允许，无重传）")
		assert.NoFileExists(t, statsPath+symlinkTmpSuffix)
		require.NoError(t, r.Close())
	})

	t.Run("close-waits-inflight-write", func(t *testing.T) {
		base := runtime.NumGoroutine()
		dir := t.TempDir()
		statsPath := filepath.Join(dir, "stats.json")
		r, err := New(Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   10,
			StatsFile: statsPath,
			Now:       statsFixedClock(),
		})
		require.NoError(t, err)

		release := make(chan struct{})
		var entered atomic.Bool
		oldRename := statsRename
		defer func() { statsRename = oldRename }()
		statsRename = func(o, n string) error {
			entered.Store(true)
			<-release
			return oldRename(o, n)
		}

		rotateOnce(t, r, "x")
		deadline := time.Now().Add(5 * time.Second)
		for !entered.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		require.True(t, entered.Load(), "写 goroutine 必须已进入注入点")

		closed := make(chan error, 1)
		go func() { closed <- r.Close() }()
		select {
		case cerr := <-closed:
			t.Fatalf("Close 必须先等待在途快照写完成（statsWg.Wait，规格 §6.5 第 4 条），却提前返回：%v", cerr)
		case <-time.After(200 * time.Millisecond):
			// 预期：Close 阻塞在 statsWg.Wait（写 goroutine 仍被注入点扣住）
		}

		close(release)
		select {
		case cerr := <-closed:
			require.NoError(t, cerr)
		case <-time.After(5 * time.Second):
			t.Fatal("释放注入后 Close 未在 5s 内返回")
		}

		assert.NoFileExists(t, statsPath+symlinkTmpSuffix, "Close 后无 .tmp 泄漏")
		data := readFile(t, statsPath)
		var snap statsSnapshot
		require.NoError(t, json.Unmarshal(data, &snap), "Close 后 stats 文件完整可解析")
		assert.EqualValues(t, 1, snap.Rotations)
		require.NoError(t, r.Close(), "重复 Close 幂等")

		// goroutine 泄漏断言（轮询内联，禁用 testify Eventually——其条件
		// goroutine 自增计数）：flusher/压缩/stats 全部收敛回基线。
		leakDeadline := time.Now().Add(5 * time.Second)
		for runtime.NumGoroutine() > base && time.Now().Before(leakDeadline) {
			time.Sleep(10 * time.Millisecond)
		}
		assert.LessOrEqual(t, runtime.NumGoroutine(), base,
			"goroutine 泄漏：base=%d now=%d", base, runtime.NumGoroutine())
	})
}

// TestStatsDisabledZeroCost 钉住 T-C4-4/A17/G3（规格 §6.6 第 3 条，01 G3
// 三零硬断言，跨平台）：--stats-file 禁用态（空零值）——
//   - 0 分配：Write 热路径 testing.AllocsPerRun 硬断言（禁用态与开启态
//     非事件路径双轮；基准佐证 = BenchmarkStatsSnapshot/Disabled，V8）；
//   - 0 goroutine：Close 后 runtime.NumGoroutine 回基线；
//   - 0 外部行为差异：确定性会话（固定时钟+已知载荷）的 stderr 与归档
//     产物（名单+内容）逐字节对照独立构造的 golden 基线，目录内禁止出现
//     stats 文件/.tmp/任何额外文件。
//
// 口径（F6/规格 §6.1）："行为差异"= 外部可观测行为（文件/stdout/stderr/
// goroutine）；关闭态 mu 下计数累计属纯内存写入，不属行为差异（其语义面
// 由 T-C4-7 钉住）。
func TestStatsDisabledZeroCost(t *testing.T) {
	t.Run("zero-alloc-write-path", func(t *testing.T) {
		payload := []byte("0123456789")
		for _, tc := range []struct {
			name  string
			stats string
		}{
			{"disabled", ""},
			{"enabled-non-event-path", "stats.json"}, // 开启态非事件 Write 路径同样 0 allocs（G1）
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cfg := Config{
					Pattern: filepath.Join(dir, "app.log"),
					MaxSize: testMaxSize, // 100×10B 远低于缓冲/切分阈值 → 纯热路径
					Now:     statsFixedClock(),
				}
				if tc.stats != "" {
					cfg.StatsFile = filepath.Join(dir, tc.stats)
				}
				r, err := New(cfg)
				require.NoError(t, err)
				defer r.Close()
				var werr error
				allocs := testing.AllocsPerRun(100, func() {
					_, werr = r.Write(payload)
				})
				require.NoError(t, werr)
				assert.Equal(t, float64(0), allocs,
					"Write 热路径必须 0 分配（G1/G3；开启态含 snap 变量不逃逸断言）")
			})
		}
	})

	t.Run("zero-goroutine-and-byte-identical-baseline", func(t *testing.T) {
		base := runtime.NumGoroutine()
		dir := t.TempDir()
		logPath := filepath.Join(dir, "app.log")
		r, err := New(Config{
			Pattern: logPath,
			MaxSize: 10,
			Verbose: true,
			Now:     statsFixedClock(), // StatsFile 零值 = 禁用
		})
		require.NoError(t, err)

		out := captureStderr(t, func() {
			_, werr := r.Write([]byte("0123456789")) // 写满（无切分）
			require.NoError(t, werr)
			rotateOnce(t, r, "x") // 切分 1：归档 app.log，新活跃 app.log.1
			rotateOnce(t, r, "y") // 切分 2：归档 app.log.1，新活跃 app.log.2
			require.NoError(t, r.Close())
		})

		// 归档产物逐字节对照独立构造的 golden 基线（名单 + 内容）。
		assert.Equal(t, []string{"app.log", "app.log.1", "app.log.2"}, listNames(t, dir),
			"禁用态目录产物 = 基线名单（禁止 stats 文件/.tmp/任何额外文件）")
		assert.Equal(t, []byte("0123456789"), readFile(t, logPath))
		assert.Equal(t, []byte("x"), readFile(t, filepath.Join(dir, "app.log.1")))
		assert.Equal(t, []byte("y"), readFile(t, filepath.Join(dir, "app.log.2")))
		// stderr 逐字节对照 golden（两条切分 verbose 行，§4.2 步骤 10 既有格式）。
		wantStderr := fmt.Sprintf("%srotated %s -> %s\n%srotated %s -> %s\n",
			MsgPrefix, logPath, filepath.Join(dir, "app.log.1"),
			MsgPrefix, filepath.Join(dir, "app.log.1"), filepath.Join(dir, "app.log.2"))
		assert.Equal(t, wantStderr, out, "禁用态 stderr 与基线逐字节一致（0 行为差异）")

		// 0 goroutine：Close 后回基线（轮询内联，同前注释）。
		deadline := time.Now().Add(5 * time.Second)
		for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		assert.LessOrEqual(t, runtime.NumGoroutine(), base,
			"goroutine 泄漏：base=%d now=%d", base, runtime.NumGoroutine())
	})
}
