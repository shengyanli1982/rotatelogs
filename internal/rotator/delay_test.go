package rotator

// delay_test.go —— C1 延迟压缩测试族（T-C1-1/2/3/4/6，规格 §8.3 / 分册 03 §2；
// T-C1-5 校验面在 validate_test.go 库层 + cmd/root_test.go execute 层双层钉住）。
//
// 测试纪律同 backlog_test.go（分册 05 §1、03 §2）：真实文件系统 + 包级注入点
// （ioCopy），禁止 mock 文件系统；新测试禁止 t.Skip（D5，双平台真绿）；禁止
// Unix 权限/句柄语义假设；同包测试串行（全仓零 t.Parallel）保证注入点替换
// 窗口安全。时间场景用 Config.Now 注入 + os.Chtimes 摆布 ModTime（DA-2）。
//
// Windows 句柄债归一（既有 SKIP6 债，非本测试族修复范围）：压缩"成功"后
// os.Remove(src) 因 src 句柄仍开而失败、src 残留——断言以 .gz 产物为准，
// 需要"src 消失"作为前提的场景由测试侧显式删除归一（与 backlog_test.go
// TestBacklogConvergence 同款处理）。

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompressDelayLatestUncompressed 钉住 T-C1-1/A7（规格 §5.2，H4"直压
// 抑制是删调用不是加逻辑"）：C1 开启时连续 N 次切分，任一时刻全序最新归档
// （刚切分文件）保持未压缩，且抑制是纯删调用——零替代机制（零新增扫描/
// goroutine/定时器，P4）。
//
// 白盒隔离说明：pendingHint 预清零 + 无清理配置 → rotate 步骤 9 门控关闭 →
// 全程零扫描，本测试断言面仅归因步骤 8 直压抑制；"最新归档在扫描侧被排除
// 出补压候选集"（§5.3）由 T-C1-2/T-C1-4 钉住——同链任务分工，避免跨任务
// 语义耦合（T-M2-2 阶段补压排除尚未接入）。
func TestCompressDelayLatestUncompressed(t *testing.T) {
	t.Run("suppression-across-rotations", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:       filepath.Join(dir, "app.log"),
			MaxSize:       10,
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		// 白盒隔离（见函数 doc）：清掉 New 的启动首扫置位（置位点 a），
		// 无清理配置下步骤 9 门控恒关。
		r.pendingHint.Store(false)

		_, err = r.Write([]byte("0123456789")) // 写满，后续以 RotateFlag 驱动切分
		require.NoError(t, err)

		base := archiveScanCount
		const rotations = 3
		// 固定名 pattern 的归档名推进：rotate k 归档 app.log[.k-1]（uniqueName
		// 序号探测，拆卸为零 → 名字单调推进）。
		archived := [rotations]string{"app.log", "app.log.1", "app.log.2"}
		for i := 0; i < rotations; i++ {
			rotateOnce(t, r, "x")
			r.compressWg.Wait() // 收敛观察窗：若直压未被抑制，.gz 必在此显现
			p := filepath.Join(dir, archived[i])
			assert.FileExists(t, p,
				"第 %d 次切分：刚切分文件（全序最新归档）必须保持存在（延迟中）", i+1)
			assert.NoFileExists(t, p+gzSuffix,
				"第 %d 次切分：全序最新归档禁止被压缩（A7，直压抑制 §5.2）", i+1)
		}
		assert.Equal(t, 0, archiveScanCount-base,
			"抑制是纯删调用：零新增扫描（G2/P4，禁止替代机制）")
		assert.False(t, r.pendingHint.Load(),
			"无置位事件（无直压即无 skip/失败）时 hint 保持清零")
		assert.False(t, r.compressBusy.Load(), "全程禁止发起任何压缩")
		for _, n := range listNames(t, dir) {
			assert.False(t, strings.HasSuffix(n, gzSuffix),
				"C1 开启健康态禁止出现任何 .gz：%s", n)
		}
	})

	t.Run("delay-off-direct-compression-intact", func(t *testing.T) {
		// 对照面（T-M2-2 检视断言）：C1 关闭（零值）时步骤 8 仅多一个布尔
		// 判断，直压行为与 M1 定型逐位一致——刚切分文件照常 .gz 化。
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  10,
			Compress: true, // CompressDelay=false（零值）
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)

		rotateOnce(t, r, "x") // 归档 app.log → 步骤 8 直压
		r.compressWg.Wait()

		gz := filepath.Join(dir, "app.log") + gzSuffix
		assert.FileExists(t, gz, "C1 off：步骤 8 直压必须保持（.gz 产出）")
		assert.Equal(t, []byte("0123456789"), gunzipFile(t, gz),
			".gz 必须完整可还原（§14.1-7）")
	})
}

// TestCompressDelaySecondNewestCompressed 钉住 T-C1-2/A8（规格 §5.3/§4.4）：
// C1 开启时补压照常收敛——延迟排除目标（全序末元素）之外的未压缩归档按
// FIFO 每扫描 ≤1 补压；停止切分并等待在途完成后，次新及更旧归档全部
// .gz、最新归档保持未压缩且内容原样可读。
//
// mtime 归一纪律（双平台确定性，Windows 时间粒度零依赖）：注入时钟
// cleanupNow 早于真实 mtime → 新产生文件（归档/.gz 产物）被 DA-2 钳制为
// cleanupNow；预置/归一文件经 Chtimes 钉住受控过去时刻——每轮扫描中
// "钳制态新归档"恒唯一且恒为全序末元素，受控文件间无同时刻歧义。
func TestCompressDelaySecondNewestCompressed(t *testing.T) {
	t.Run("whitebox-convergence-sorted-false", func(t *testing.T) {
		// MaxBackups=0 → sorted=false 分支：C1 开启时一次原地 sortByModTime
		// 两用（首端补压/末端延迟排除，H3/H5），白盒直调 maintainArchives
		// （TestBacklogConvergence 同款先例，隔离门控聚焦选择语义）。
		dir := t.TempDir()
		active := filepath.Join(dir, "app.log")
		touchFile(t, active, cleanupNow)
		const backlog = 4
		seeds := make([]string, backlog)
		seedMods := make([]time.Time, backlog)
		for i := 1; i <= backlog; i++ {
			seeds[i-1] = filepath.Join(dir, fmt.Sprintf("app.log.%d", i))
			seedMods[i-1] = cleanupNow.Add(-time.Duration(backlog-i+1) * time.Hour) // .1 最旧 … .4 最新
			backlogTouch(t, seeds[i-1], seedMods[i-1])
		}

		r := &Rotator{cfg: Config{
			Pattern:       filepath.Join(dir, "app.log"),
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return cleanupNow },
		}, path: active}
		r.pendingHint.Store(true) // 积压态（置位点 a/b/c 之后的形态）

		base := archiveScanCount
		for round := 1; round <= backlog-1; round++ {
			r.maintainArchives()
			r.compressWg.Wait()
			require.Equal(t, round, archiveScanCount-base, "每轮恰一次统一扫描（R2）")
			// Windows 句柄债归一（既有 SKIP6 债）：压缩成功后 Remove(src)
			// 失败、src 残留；测试侧删除使双平台走同一断言路径（Unix no-op）。
			_ = os.Remove(seeds[round-1])
			// .gz 产物 mtime 归一：继承 src 的受控时刻——否则产物真实 mtime
			// 被钳为 cleanupNow 冒充全序末元素（延迟槽位被 .gz 占据 → S6
			// 空操作 → 最新归档失去延迟保护，偏离本测试钉住的稳态语义）。
			require.NoError(t, os.Chtimes(seeds[round-1]+gzSuffix, seedMods[round-1], seedMods[round-1]))
			for i := 1; i <= backlog; i++ {
				gz := seeds[i-1] + gzSuffix
				if i <= round {
					assert.FileExists(t, gz, "FIFO 最旧优先：第 %d 轮应已补压 app.log.%d", round, i)
				} else {
					assert.NoFileExists(t, gz,
						"第 %d 轮：app.log.%d 不得被压缩（每扫描 ≤1；最新归档恒排除）", round, i)
				}
			}
			assert.True(t, r.pendingHint.Load(), "pending>0 期间保持置位（round %d）", round)
		}
		// 收官轮：仅剩延迟中最新 → pending=0 → 唯一清零点生效。
		r.maintainArchives()
		r.compressWg.Wait()
		assert.False(t, r.pendingHint.Load(),
			"延迟中归档不计入 pending（候选集口径，§6.3）：pending=0 → 清零")
		assert.NoFileExists(t, seeds[backlog-1]+gzSuffix,
			"最新归档（延迟中）禁止被补压（A7/A8 边界，D2 全序末元素排除）")
		assert.Equal(t, []byte("x"), readFile(t, seeds[backlog-1]),
			"延迟中归档内容原样保留（tail 式读者可读，§5.1 用途）")
		for i := 1; i <= backlog-1; i++ {
			assert.Equal(t, []byte("x"), gunzipFile(t, seeds[i-1]+gzSuffix),
				"次新及更旧全部 .gz 且完整可还原（A8/§14.1-7）：app.log.%d", i)
		}
		r.mu.Lock()
		ledgerLen := len(r.compressAttempts)
		r.mu.Unlock()
		assert.Zero(t, ledgerLen, "健康收敛：账本条目全部剪枝（Unix nil / Windows 空表同判）")
	})

	t.Run("e2e-rotations-sorted-true", func(t *testing.T) {
		// rotate 驱动端到端（MaxBackups>0 → 步骤 9 每切分必扫描，sorted=true
		// 分支：延迟排除复用 evictExcess 已排序幸存者尾部，零额外排序）。
		// 名字确定性：时间 pattern + 每轮递进 1s 的注入时钟 → 每次切分产生
		// 唯一归档名（禁止固定名——Unix/归一删除 src 后 uniqueName 复用被
		// 释放的名字，旧 .gz 与新归档撞名污染断言面）；归档名仍动态捕获，
		// 断言以实际名字/内容为准。
		dir := t.TempDir()
		now := cleanupNow
		r, err := New(Config{
			Pattern:       filepath.Join(dir, "app-%H%M%S.log"),
			MaxSize:       10,
			MaxBackups:    10, // 清理配置：每切分扫描（隔离 pendingHint 门控变量）
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return now },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789")) // 填满；names[0] 内容
		require.NoError(t, err)

		const rotations = 4
		payloads := [rotations]string{"a", "b", "c", "d"} // 第 j 次切分写入新活跃的载荷
		names := make([]string, 0, rotations+1)
		r.mu.Lock()
		names = append(names, r.path) // names[0] = 初始活跃（内容 "0123456789"）
		r.mu.Unlock()

		base := archiveScanCount
		for j := 1; j <= rotations; j++ {
			now = now.Add(time.Second) // 唯一归档名推进（app-120000 → app-120001 …）
			rotateOnce(t, r, payloads[j-1])
			r.mu.Lock()
			names = append(names, r.path) // names[j] = 本轮新活跃（= 下轮将归档者）
			r.mu.Unlock()
			r.compressWg.Wait()
			require.Equal(t, j, archiveScanCount-base, "清理配置下每切分恰一次扫描（round %d）", j)

			archived := names[j-1] // 本轮刚归档（全序最新 → 延迟中）
			assert.FileExists(t, archived, "第 %d 次切分：刚归档文件保持存在（延迟中）", j)
			assert.NoFileExists(t, archived+gzSuffix,
				"第 %d 次切分：最新归档（延迟中）禁止被压缩（A7）", j)
			if j >= 2 {
				prev := names[j-2] // 上一轮归档：本轮降级为次新 → 获补压（A8）
				assert.FileExists(t, prev+gzSuffix,
					"第 %d 次切分：次新归档必须已获补压（降级 → FIFO）", j)
				_ = os.Remove(prev) // Windows 句柄债归一（Unix no-op）
				// .gz 产物 mtime 归一至受控过去（真实 mtime 钳制为 now 会
				// 冒充末元素；见 whitebox 子测试同款注释）。
				gzMod := cleanupNow.Add(-time.Duration(30-j) * time.Hour)
				require.NoError(t, os.Chtimes(prev+gzSuffix, gzMod, gzMod))
			}
			// 本轮归档 mtime 归一至受控过去：下一轮扫描中新一轮归档（钳制
			// 至递进 now）恒唯一末元素，本文件成为确定的次新候选。
			archMod := cleanupNow.Add(-time.Duration(40-j) * time.Hour)
			require.NoError(t, os.Chtimes(archived, archMod, archMod))
		}
		// 停止切分 + 在途已收敛（每轮 Wait）：次新及更旧全部 .gz、最新未压缩。
		wantContent := [4]string{"0123456789", "a", "b", "c"} // names[0..3] 归档内容
		for j := 0; j <= 2; j++ {
			assert.Equal(t, []byte(wantContent[j]), gunzipFile(t, names[j]+gzSuffix),
				"%s 的 .gz 必须完整可还原（A8）", names[j])
		}
		assert.NoFileExists(t, names[3]+gzSuffix, "最新归档（延迟中）禁止 .gz")
		assert.Equal(t, []byte(wantContent[3]), readFile(t, names[3]),
			"延迟中归档内容原样保留")
		assert.FileExists(t, names[4], "活跃文件禁止进入任何压缩/清理迁移（不变量 1）")
	})
}

// TestCompressDelayTieBreak 钉住 T-C1-4/A10（规格 §5.3，H5）：延迟排除目标
// = cleanup 同源全序（compareArchive）末元素——同 ModTime 时 name 字典序最大
// 者为最新；DA-2 被钳制者（未来 mtime）禁止判为最新（视为更旧）；末元素判定
// 与全序排序等价且可重复（乱序喂入同结果）；在途 src 跳过语义（口径 (a)：
// 延迟豁免只作用于扫描集合末元素，03 §1 步骤 5 二选一钉住，禁止混用 (b)）。
func TestCompressDelayTieBreak(t *testing.T) {
	newDelayRotator := func(dir string) *Rotator {
		active := filepath.Join(dir, "app.log")
		touchFile(t, active, cleanupNow)
		r := &Rotator{cfg: Config{
			Pattern:       filepath.Join(dir, "app.log"),
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return cleanupNow },
		}, path: active}
		r.pendingHint.Store(true)
		return r
	}

	t.Run("same-mod-name-max-is-newest", func(t *testing.T) {
		// 同 ModTime 平局：name 字典序最大者（.9）为最新 → 延迟排除；
		// .1.gz 非候选（.gz 过滤）→ pending=0 → 唯一清零点。判定错误
		// （如 name 降序 tie-break）会使 .9 被补压 —— 断言面区分。
		dir := t.TempDir()
		plain := filepath.Join(dir, "app.log.9")
		backlogTouch(t, plain, cleanupNow.Add(-time.Hour))
		gzLeftover := filepath.Join(dir, "app.log.1.gz")
		backlogTouch(t, gzLeftover, cleanupNow.Add(-time.Hour)) // 与 .9 同刻

		r := newDelayRotator(dir)
		sameMod := cleanupNow.Add(-time.Hour)
		r.compressBacklog([]archiveFile{
			{dir: dir, name: "app.log.9", mod: sameMod},
			{dir: dir, name: "app.log.1.gz", mod: sameMod},
		}, false, nil)
		r.compressWg.Wait()
		assert.NoFileExists(t, plain+gzSuffix,
			"同 ModTime 下 name 字典序最大者为最新 → 延迟排除，禁止补压")
		assert.Equal(t, []byte("x"), readFile(t, plain), "延迟中内容原样")
		assert.False(t, r.compressBusy.Load(), "无合格候选禁止发起")
		assert.False(t, r.pendingHint.Load(),
			".gz 非候选 + 最新延迟 → pending=0 → 清零（豁免对 .gz 末元素为空操作，S6 同族语义）")
	})

	t.Run("same-mod-fifo-oldest-selected", func(t *testing.T) {
		// 同 ModTime 多候选：延迟排除 name 最大者（.9），补压取全序首元素
		// （name 最小 .1，FIFO），中间者（.5）本轮不动（每扫描 ≤1）。
		dir := t.TempDir()
		for _, n := range []string{"app.log.1", "app.log.5", "app.log.9"} {
			backlogTouch(t, filepath.Join(dir, n), cleanupNow.Add(-time.Hour))
		}
		r := newDelayRotator(dir)
		sameMod := cleanupNow.Add(-time.Hour)
		r.compressBacklog([]archiveFile{
			{dir: dir, name: "app.log.5", mod: sameMod},
			{dir: dir, name: "app.log.9", mod: sameMod},
			{dir: dir, name: "app.log.1", mod: sameMod},
		}, false, nil)
		r.compressWg.Wait()
		assert.FileExists(t, filepath.Join(dir, "app.log.1")+gzSuffix, "FIFO 首元素（name 最小）获补压")
		assert.NoFileExists(t, filepath.Join(dir, "app.log.5")+gzSuffix, "每扫描 ≤1：中间者本轮不动")
		assert.NoFileExists(t, filepath.Join(dir, "app.log.9")+gzSuffix, "name 最大者延迟排除")
		assert.True(t, r.pendingHint.Load(), "pending=2>0 → 保持置位")
		_ = os.Remove(filepath.Join(dir, "app.log.1")) // Windows 句柄债归一
	})

	t.Run("clamped-never-newest", func(t *testing.T) {
		// DA-2 钳制 tie-break：同 mod 值下被钳制者在前（视为更旧）——
		// 钳制态 ".9" 禁止判为最新；未钳制 ".2"（name 最大）为末元素延迟
		// 排除；补压取全序首元素 = 钳制 ".9"。判定方向错误（钳制者最新）
		// 会压缩 ".1" —— 断言面区分。
		dir := t.TempDir()
		for _, n := range []string{"app.log.9", "app.log.1", "app.log.2"} {
			backlogTouch(t, filepath.Join(dir, n), cleanupNow)
		}
		r := newDelayRotator(dir)
		r.compressBacklog([]archiveFile{
			{dir: dir, name: "app.log.9", mod: cleanupNow, clamped: true}, // 钳制 → 更旧
			{dir: dir, name: "app.log.1", mod: cleanupNow},
			{dir: dir, name: "app.log.2", mod: cleanupNow}, // 未钳制 name 最大 → 最新
		}, false, nil)
		r.compressWg.Wait()
		assert.FileExists(t, filepath.Join(dir, "app.log.9")+gzSuffix,
			"钳制者视为更旧：全序首元素获补压")
		assert.NoFileExists(t, filepath.Join(dir, "app.log.1")+gzSuffix)
		assert.NoFileExists(t, filepath.Join(dir, "app.log.2")+gzSuffix,
			"未钳制 name 最大者为最新 → 延迟排除（被钳制者禁判最新）")
		_ = os.Remove(filepath.Join(dir, "app.log.9")) // Windows 句柄债归一
	})

	t.Run("last-element-equivalence-repeatable", func(t *testing.T) {
		// 末元素判定与 sortByModTime 全序等价、乱序喂入同结果、重复运行
		// 可重复（P2：禁止为"最新"单独排序/副本——一次排序两用即末元素
		// 恒等于全序排序副本的末位）。
		mods := []time.Time{
			cleanupNow.Add(-4 * time.Hour),
			cleanupNow.Add(-3 * time.Hour),
			cleanupNow.Add(-2 * time.Hour),
			cleanupNow.Add(-1 * time.Hour),
		}
		names := []string{"app.log.1", "app.log.2", "app.log.3", "app.log.4"}
		canonical := make([]archiveFile, len(names))
		for i := range canonical {
			canonical[i] = archiveFile{name: names[i], mod: mods[i]}
		}
		wantOrder := slices.Clone(canonical)
		sortByModTime(wantOrder) // 全序参照：首=补压目标，末=延迟排除目标
		perms := [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}, {2, 0, 3, 1}}
		for run, perm := range perms {
			for rep := 0; rep < 2; rep++ { // 每排列重复 2 次：可重复性
				dir := t.TempDir()
				for _, n := range names {
					touchFile(t, filepath.Join(dir, n), time.Time{})
				}
				files := make([]archiveFile, len(perm))
				for k, idx := range perm {
					files[k] = archiveFile{dir: dir, name: names[idx], mod: mods[idx]}
				}
				r := newDelayRotator(dir)
				r.compressBacklog(files, false, nil)
				r.compressWg.Wait()
				head := filepath.Join(dir, wantOrder[0].name)
				tail := filepath.Join(dir, wantOrder[len(wantOrder)-1].name)
				assert.FileExists(t, head+gzSuffix,
					"perm %d rep %d：全序首元素（最旧）必须获补压", run, rep)
				assert.NoFileExists(t, tail+gzSuffix,
					"perm %d rep %d：全序末元素（最新）必须延迟排除（与排序副本等价）", run, rep)
				assert.Equal(t, []byte("x"), readFile(t, tail), "延迟中内容原样")
				_ = os.Remove(head) // Windows 句柄债归一
			}
		}
	})

	t.Run("inflight-src-skip-caliber-a", func(t *testing.T) {
		// 在途 src 跳过（H5，口径 (a) 钉住）：matchArchives 已将在途 src
		// 排除出扫描集合——延迟豁免只作用于**扫描集合**末元素；在途 src
		// 完成压缩变 .gz 后，下轮末元素自然前移。禁止误判"无候选"：其余
		// 未压缩归档照常参与补压 FIFO（T-C1-4 扩展，05 §3.2）。
		dir := t.TempDir()
		a := filepath.Join(dir, "app.log.1")
		b := filepath.Join(dir, "app.log.2")
		src := filepath.Join(dir, "app.log.9") // 在途 src（逻辑全序最新，扫描已排除）
		backlogTouch(t, a, cleanupNow.Add(-3*time.Hour))
		backlogTouch(t, b, cleanupNow.Add(-1*time.Hour))
		backlogTouch(t, src, cleanupNow)

		// 形态 1：扫描集合仍有多个候选 → 末元素（.2）延迟排除，其余（.1）
		// 照常补压（"跳过而非误判无候选"）。
		r1 := newDelayRotator(dir)
		r1.compressBacklog([]archiveFile{
			{dir: dir, name: "app.log.1", mod: cleanupNow.Add(-3 * time.Hour)},
			{dir: dir, name: "app.log.2", mod: cleanupNow.Add(-1 * time.Hour)},
		}, false, &compressRecord{src: filepath.Clean(src), gz: filepath.Clean(src + gzSuffix)})
		r1.compressWg.Wait()
		assert.FileExists(t, a+gzSuffix, "在途 src 逻辑最新时其余归档照常补压（禁误判无候选）")
		assert.NoFileExists(t, b+gzSuffix, "扫描集合末元素（次新）承接延迟豁免（口径 (a)）")
		assert.NoFileExists(t, src+gzSuffix, "在途 src 禁止被再次发起（扫描集合精确排除）")
		_ = os.Remove(a) // Windows 句柄债归一

		// 形态 2（退化）：扫描集合仅剩次新一个 → 其承接延迟豁免 → 无候选、
		// pending=0 清零；禁止把在途 src 当作"延迟槽已占"而放行补压次新。
		dir2 := t.TempDir()
		b2 := filepath.Join(dir2, "app.log.2")
		src2 := filepath.Join(dir2, "app.log.9")
		backlogTouch(t, b2, cleanupNow.Add(-1*time.Hour))
		backlogTouch(t, src2, cleanupNow)
		r2 := newDelayRotator(dir2)
		r2.compressBacklog([]archiveFile{
			{dir: dir2, name: "app.log.2", mod: cleanupNow.Add(-1 * time.Hour)},
		}, false, &compressRecord{src: filepath.Clean(src2), gz: filepath.Clean(src2 + gzSuffix)})
		r2.compressWg.Wait()
		assert.NoFileExists(t, b2+gzSuffix, "唯一幸存者=扫描集合末元素 → 延迟排除（口径 (a)）")
		assert.Equal(t, []byte("x"), readFile(t, b2), "延迟中内容原样")
		assert.False(t, r2.compressBusy.Load(), "无候选禁止发起")
		assert.False(t, r2.pendingHint.Load(), "pending=0 → 清零（延迟中不计入 pending）")
	})
}

// TestCompressDelayRestartRecovery 钉住 T-C1-6（规格 §5.4，D2 无状态重启
// 恢复；03 §1 步骤 6——零新增代码，语义由既有机制自然成立）：
//   - 重启重判定：账本/延迟标记均进程内存，重启即空；New 置位点 a 保证
//     首次切分触发扫描，按 §5.3 同一口径重新判定延迟中；
//   - 追加打开活跃文件（O_APPEND 幂等）不产生新归档、不触发扫描；
//   - 唯一未压缩归档保持延迟中：扫描后 pending=0 → pendingHint 清零 →
//     后续切分零新增扫描（健康态承诺保持，§4.2/G2 门控语义 C1 态延伸）；
//   - 重启前 C1 关闭期遗留 .gz 为最新时豁免为空操作（S6：禁止解压），
//     其余未压缩归档全部参与补压 FIFO。
//
// 禁止新增任何恢复逻辑或延迟豁免/预留分支（T-M2-5 评审检视项：本任务
// diff 仅测试文件）。
func TestCompressDelayRestartRecovery(t *testing.T) {
	delayCfg := func(dir string) Config {
		return Config{
			Pattern:       filepath.Join(dir, "app.log"),
			MaxSize:       10,
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return cleanupNow },
		}
	}

	t.Run("restart-rejudges-delayed-and-backfills", func(t *testing.T) {
		// 预置上一进程遗留归档集 → 重启（New）→ 首次切分扫描按同一口径
		// 重判定：最新未压缩归档（本轮切分产物）保持未压、次新获补压。
		dir := t.TempDir()
		gzOld := filepath.Join(dir, "app.log.1.gz") // 历史 .gz（上进程 C3 产物）
		require.NoError(t, os.WriteFile(gzOld, []byte("legacy-gz"), filePerm))
		old := cleanupNow.Add(-3 * time.Hour)
		require.NoError(t, os.Chtimes(gzOld, old, old))
		a2 := filepath.Join(dir, "app.log.2") // 遗留未压缩最新归档
		backlogTouch(t, a2, cleanupNow.Add(-time.Hour))
		active := filepath.Join(dir, "app.log")
		require.NoError(t, os.WriteFile(active, []byte("prior-session"), filePerm))

		baseNew := archiveScanCount
		r, err := New(delayCfg(dir))
		require.NoError(t, err)
		defer r.Close()
		require.True(t, r.pendingHint.Load(), "New(Compress=true) 必须置位（置位点 a，D2 重启恢复）")
		require.Equal(t, 0, archiveScanCount-baseNew, "New 内禁止扫描（启动零新增 IO）")
		require.Nil(t, r.compressAttempts, "重启后账本必须为空（进程内存态，P10 禁止持久化）")

		rotateOnce(t, r, "n") // 首次切分：归档 app.log（钳制态最新）→ 触发扫描
		r.compressWg.Wait()
		assert.Equal(t, 1, archiveScanCount-baseNew, "重启后首次切分必须触发扫描")
		assert.FileExists(t, a2+gzSuffix, "次新未压缩归档必须获补压（重启重判定）")
		assert.Equal(t, []byte("x"), gunzipFile(t, a2+gzSuffix), ".gz 完整可还原")
		assert.Equal(t, []byte("legacy-gz"), readFile(t, gzOld), "历史 .gz 原样保留")
		assert.FileExists(t, active, "最新归档（本轮切分产物）保持未压缩（延迟中）")
		assert.NoFileExists(t, active+gzSuffix)
		assert.Equal(t, []byte("prior-session"), readFile(t, active), "延迟中内容原样可读")
	})

	t.Run("sole-archive-delayed-zero-scan-after-clear", func(t *testing.T) {
		// 全新目录：首切分后唯一归档 = 全序末元素 → 延迟中保持、pending=0
		// → 清零；其后无置位事件的切分零新增扫描（健康态承诺，03 §1 步骤 6）。
		dir := t.TempDir()
		baseNew := archiveScanCount
		r, err := New(delayCfg(dir))
		require.NoError(t, err)
		defer r.Close()
		require.Equal(t, 0, archiveScanCount-baseNew)
		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)

		rotateOnce(t, r, "a") // 首扫：唯一归档延迟中 → pending=0 → 清零
		r.compressWg.Wait()
		base := archiveScanCount
		require.Equal(t, 1, base-baseNew, "首扫每进程恰 1 次")
		assert.False(t, r.pendingHint.Load(), "唯一归档延迟中不计 pending → 清零（唯一清零点）")
		assert.FileExists(t, filepath.Join(dir, "app.log"), "唯一归档保持延迟中（未压缩）")
		assert.NoFileExists(t, filepath.Join(dir, "app.log")+gzSuffix)

		for round := 1; round <= 2; round++ {
			rotateOnce(t, r, "b")
			r.compressWg.Wait()
			assert.Equal(t, 0, archiveScanCount-base,
				"清零后无置位事件：切分零新增扫描（round %d，§4.2 门控 C1 态）", round)
		}
		for _, n := range listNames(t, dir) {
			assert.False(t, strings.HasSuffix(n, gzSuffix),
				"全程无压缩发起：禁止任何 .gz：%s", n)
		}
		assert.False(t, r.compressBusy.Load())
	})

	t.Run("append-open-does-not-disturb", func(t *testing.T) {
		// 重启追加打开活跃文件（O_APPEND 幂等）：不产生新归档、不触发扫描、
		// 延迟判定不受扰动（唯一归档保持延迟中）。
		dir := t.TempDir()
		a1 := filepath.Join(dir, "app.log.1") // 唯一归档（上进程遗留）
		backlogTouch(t, a1, cleanupNow.Add(-time.Hour))
		active := filepath.Join(dir, "app.log")
		require.NoError(t, os.WriteFile(active, []byte("existing"), filePerm))

		baseNew := archiveScanCount
		r, err := New(delayCfg(dir))
		require.NoError(t, err)
		defer r.Close()
		assert.Equal(t, 0, archiveScanCount-baseNew, "New 追加打开禁止扫描")
		assert.ElementsMatch(t, []string{"app.log", "app.log.1"}, listNames(t, dir),
			"追加打开不产生新归档（幂等，§5.4）")

		_, err = r.Write([]byte("t")) // 追加写入（size 8+1 < MaxSize=10，无切分触发）
		require.NoError(t, err)
		require.NoError(t, r.Flush()) // 落盘后再断言磁盘内容（写入先进 bufio 缓冲）
		assert.Equal(t, 0, archiveScanCount-baseNew, "无切分即无扫描")
		assert.Equal(t, []byte("x"), readFile(t, a1), "延迟判定不受追加打开扰动")
		assert.NoFileExists(t, a1+gzSuffix)
		assert.Equal(t, []byte("existingt"), readFile(t, active), "O_APPEND 追加语义保持")
	})

	t.Run("legacy-gz-newest-is-noop", func(t *testing.T) {
		// 重启前 C1 关闭期遗留 .gz 恰为全序最新（S6）：豁免为空操作——
		// 禁止解压；其余未压缩归档全部参与补压 FIFO（不得误判"无候选"）。
		// 排序面同时钉住 DA-2：钳制态新归档（clamped）在同 mod 值下排在
		// 未钳制遗留 .gz 之前（被钳制者视为更旧，禁判最新）。
		dir := t.TempDir()
		a2 := filepath.Join(dir, "app.log.2")
		backlogTouch(t, a2, cleanupNow.Add(-2*time.Hour))
		gzNewest := filepath.Join(dir, "app.log.8.gz") // 遗留 .gz，mtime 恰为注入 now（未钳制）
		require.NoError(t, os.WriteFile(gzNewest, []byte("legacy-gz"), filePerm))
		require.NoError(t, os.Chtimes(gzNewest, cleanupNow, cleanupNow))
		active := filepath.Join(dir, "app.log")
		require.NoError(t, os.WriteFile(active, []byte("prior"), filePerm))

		r, err := New(delayCfg(dir))
		require.NoError(t, err)
		defer r.Close()
		rotateOnce(t, r, "n") // 归档 app.log（真实 mtime → 钳制态）
		r.compressWg.Wait()

		assert.FileExists(t, a2+gzSuffix,
			"最新为遗留 .gz 时豁免为空操作：其余未压缩照常补压（S6，禁误判无候选）")
		assert.Equal(t, []byte("legacy-gz"), readFile(t, gzNewest), "禁止解压/改写遗留 .gz")
		assert.NoFileExists(t, filepath.Join(dir, "app.log.8"), "禁止解压产生未压缩形态")
		assert.Equal(t, []byte("prior"), readFile(t, active),
			"钳制态新归档非末元素（.gz 未钳制同刻在后）→ 仍为候选，但每扫描 ≤1 本轮排队")
		assert.NoFileExists(t, active+gzSuffix)
		assert.True(t, r.pendingHint.Load(), "pending=2（a2+新归档）>0 → 保持置位")
	})
}

// TestCompressDelayTailAcrossRotation 钉住 T-C1-3/A9（规格 §5.1 用例价值面）：
// 持开最新归档（延迟中）的 fd 持续读取，跨越 ≥2 次切分——期间该归档被降级
// 并补压（.gz 产出、Unix 删 src），持开 fd 必须仍能读到该归档全部字节
// （tail -f / 旧式采集器跨轮转安全读取即 C1 的存在理由）。
//
// 时间/名字确定性：时间 pattern + 每轮递进 1s 注入时钟 → 归档名唯一且
// 字典序=时间序；真实 mtime 钳制至扫描 now → 同轮钳制值相同、名字序裁决
// （%H%M%S 零填充保证与创建序一致），零 Windows 时间粒度依赖。
func TestCompressDelayTailAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	now := cleanupNow
	r, err := New(Config{
		Pattern:       filepath.Join(dir, "app-%H%M%S.log"),
		MaxSize:       10,
		MaxBackups:    10, // 清理配置：每切分必扫描（隔离门控变量）
		Compress:      true,
		CompressDelay: true,
		Now:           func() time.Time { return now },
	})
	require.NoError(t, err)
	defer r.Close()
	_, err = r.Write([]byte("0123456789"))
	require.NoError(t, err)

	// 切分 1：names0 归档（唯一 → 延迟中）。
	now = now.Add(time.Second)
	r.mu.Lock()
	names0 := r.path
	r.mu.Unlock()
	rotateOnce(t, r, "a")
	r.compressWg.Wait()
	require.Equal(t, filepath.Join(dir, "app-120000.log"), names0)
	assert.NoFileExists(t, names0+gzSuffix, "切分 1：唯一归档延迟中未压缩")

	// 持开 fd（tail 式读者）：以下全部切分与压缩发生在 fd 打开期间。
	reader, err := os.Open(names0)
	require.NoError(t, err)
	defer reader.Close()

	// 切分 2（跨切分 #1）：names1 归档为新延迟中；names0 降级 → 获补压。
	now = now.Add(time.Second)
	rotateOnce(t, r, "b")
	r.compressWg.Wait()
	require.FileExists(t, names0+gzSuffix, "降级归档必须被补压（A9 的威胁面成立）")
	assert.Equal(t, []byte("0123456789"), gunzipFile(t, names0+gzSuffix),
		"压缩产物完整可还原（零丢失）")
	// 白盒将 names0 置为已放弃：隔离 Windows Remove(src) 句柄债的再选择面
	// （持开 fd 下 src 残留/删除挂起两种形态均属既有债，非本测试断言面；
	// 已放弃排除使后续扫描对其零再发起，双平台确定，TestAttemptLedgerPruning
	// 同款白盒先例）。
	r.mu.Lock()
	if r.compressAttempts == nil {
		r.compressAttempts = make(map[archiveKey]int, 1)
	}
	r.compressAttempts[archiveKey{dir: filepath.Dir(names0), name: filepath.Base(names0)}] = CompressMaxAttempts
	r.mu.Unlock()
	_ = os.Remove(names0) // Unix：压缩已删（no-op）；Windows：清理残留 src（持 fd 下删除挂起，合法）

	// 切分 3（跨切分 #2）：names2 归档（延迟中）；names1 降级获补压。
	now = now.Add(time.Second)
	rotateOnce(t, r, "c")
	r.compressWg.Wait()
	assert.FileExists(t, filepath.Join(dir, "app-120001.log")+gzSuffix,
		"切分 3：上一轮归档降级获补压")
	assert.NoFileExists(t, names0+seqSeparator+"1"+gzSuffix,
		"已放弃排除：禁止对 names0 再发起产生序号产物")
	assert.NoFileExists(t, filepath.Join(dir, "app-120002.log")+gzSuffix,
		"切分 3 最新归档保持延迟中")

	// A9 核心断言：持开 fd 跨 2 次切分 + 压缩删除后仍读到全部字节。
	got, err := io.ReadAll(reader)
	require.NoError(t, err,
		"持开 fd 必须可读跨轮转（Unix：unlink 不影响已开 fd；Windows：share-delete 语义）")
	assert.Equal(t, "0123456789", string(got), "必须读到该归档全部字节（A9）")
}
