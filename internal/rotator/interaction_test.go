package rotator

// interaction_test.go —— T-INT-1 归档生命周期三方交互判定表全量钉住
// （C1×C3×清理，规格 §3.2 表 A4+B8+C14=26 行，A12/A13；分册 03 §2、05 §3.1）。
//
// 表维度：归档形态 ∈ {未压缩, 在途压缩, 已压缩 .gz, 已放弃}；C1 ∈ {off,
// on-最新, on-非最新}；清理命中 ∈ {否, 是}（MaxAge 或 MaxBackups 任一要求
// 删除，两者行为一致取更严格，合并为一列——语义与既有 cleanup 完全相同）。
// 行号即子测试名（A1..A4 / B1..B8 / C1r..C14r），与规格 §3.2 判定表一一对应。
//
// 构造纪律（分册 05 §1）：白盒直调 maintainArchives（绕过 rotate 门控，
// TestBacklogConvergence/TestAttemptLedgerPruning 同款先例）；真实文件系统、
// 禁止 mock；在途压缩经 compressing.Store(rec) 白盒构造（B/C 表在途行的
// 清理侧语义），"在途不可中断 + 压缩至完成"的真实 goroutine 面由 C7r 以
// ioCopy 阻塞注入钉住（TestCloseNoNewBacklog 同款模式）；双平台真绿禁
// t.Skip；Windows Remove(src) 句柄债由 normalizeGzSrc 归一（既有 SKIP6 债，
// 非本表修复范围）。
//
// 覆盖说明：
//   - A12（清理优先）：A2/A4/B2/B4/B6/B8/C2r/C4r/C6r/C9r/C11r/C14r 命中即删
//     禁先压；B3/B4/C5r/C6r/C7r 在途精确排除 + 占 1 名额。
//   - C1r 行的"切分直压被抑制（§5.2）"半句属 rotate 步骤 8 行为面，由
//     T-C1-1（delay_test.go）钉住；本表 C1r 行钉住其扫描侧（排除出候选集）。
//   - C7r 行"延迟判定仅作用于发起时刻 + 禁止中断 + 压缩至完成"以真实
//     阻塞在途构造全钉住。

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// matrixEnv 是判定表行的白盒环境：固定名 pattern（app.log，白盒无切分故无
// 名字复用问题）+ 注入时钟 cleanupNow + 受控 mtime 种子（零 Windows 时间
// 粒度依赖）。pendingHint 预置为积压态——maintainArchives 直调不经门控，
// 预置仅为使"清零/保持"断言可观察（Compress=false 的表 A 行不触碰 hint，
// 其不变量 5 断言面为账本 nil + busy false + 零 .gz 变化）。
type matrixEnv struct {
	t   *testing.T
	dir string
	r   *Rotator
}

func newMatrixEnv(t *testing.T, compress, delay bool, maxAge, maxBackups int) *matrixEnv {
	t.Helper()
	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	touchFile(t, active, cleanupNow)
	r := &Rotator{cfg: Config{
		Pattern:       filepath.Join(dir, "app.log"),
		MaxAge:        maxAge,
		MaxBackups:    maxBackups,
		Compress:      compress,
		CompressDelay: delay,
		Now:           func() time.Time { return cleanupNow },
	}, path: active}
	r.pendingHint.Store(true)
	return &matrixEnv{t: t, dir: dir, r: r}
}

// seed 预置未压缩归档（内容 "x"，mtime 受控）。
func (e *matrixEnv) seed(name string, mod time.Time) string {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	touchFile(e.t, p, mod)
	return p
}

// seedGz 预置历史遗留 .gz（内容为字面量占位——判定表各消费面（清理匹配/
// 候选资格/延迟排除）均不解析 .gz 内容；内容完整性断言由 T-C1-2/T-C3 族承担）。
func (e *matrixEnv) seedGz(name string, mod time.Time) string {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	require.NoError(e.t, os.WriteFile(p, []byte("legacy-gz"), filePerm))
	require.NoError(e.t, os.Chtimes(p, mod, mod))
	return p
}

// seedData 预置带指定内容的未压缩归档（C7r 在途压缩还原断言用）。
func (e *matrixEnv) seedData(name string, data string, mod time.Time) string {
	e.t.Helper()
	p := filepath.Join(e.dir, name)
	require.NoError(e.t, os.WriteFile(p, []byte(data), filePerm))
	require.NoError(e.t, os.Chtimes(p, mod, mod))
	return p
}

// setInflight 白盒构造在途压缩记录（等价 compressAsync 发布记录后、goroutine
// 完成前；TestAttemptLedgerPruning 同款先例）。返回 rec 供"记录未被打断"断言。
func (e *matrixEnv) setInflight(src string) *compressRecord {
	e.t.Helper()
	rec := &compressRecord{src: filepath.Clean(src), gz: filepath.Clean(src + gzSuffix)}
	e.r.compressing.Store(rec)
	return rec
}

// setAbandoned 预置账本已放弃条目（累计达上限）。
func (e *matrixEnv) setAbandoned(paths ...string) {
	e.t.Helper()
	if e.r.compressAttempts == nil {
		e.r.compressAttempts = make(map[archiveKey]int, len(paths))
	}
	for _, p := range paths {
		e.r.compressAttempts[archiveKey{dir: filepath.Dir(p), name: filepath.Base(p)}] = CompressMaxAttempts
	}
}

// run 执行一次统一扫描（清理先于补压，D3）并收敛在途压缩。
func (e *matrixEnv) run() {
	e.t.Helper()
	e.r.maintainArchives()
	e.r.compressWg.Wait()
}

// normalizeGzSrc 是 Windows 句柄债归一：.gz 已产出而 src 残留时测试侧删除
// （Unix 压缩成功已删 src，为 no-op），使双平台走同一幸存者集合断言。
func (e *matrixEnv) normalizeGzSrc(src string) {
	e.t.Helper()
	if _, err := os.Stat(src + gzSuffix); err == nil {
		_ = os.Remove(src)
	}
}

// names 返回当前目录幸存者基名集合。
func (e *matrixEnv) names() []string {
	e.t.Helper()
	return listNames(e.t, e.dir)
}

// ledgerLen 返回账本条目数（mu 下读取）。
func (e *matrixEnv) ledgerLen() int {
	e.r.mu.Lock()
	defer e.r.mu.Unlock()
	return len(e.r.compressAttempts)
}

// 判定表时间轴常量（全部早于 cleanupNow，零 DA-2 钳制介入；expired 超
// MaxAge=7 天 cutoff）。
var (
	mxOldest  = cleanupNow.Add(-4 * time.Hour)
	mxOlder   = cleanupNow.Add(-3 * time.Hour)
	mxFresh   = cleanupNow.Add(-1 * time.Hour)
	mxExpired = cleanupNow.AddDate(0, 0, -10)
)

// TestArchiveInteractionMatrix 钉住 T-INT-1/A12/A13：规格 §3.2 判定表
// 26 行逐行用例（行号即子测试名）。
func TestArchiveInteractionMatrix(t *testing.T) {
	rows := []struct {
		id string
		fn func(t *testing.T)
	}{
		// ============ 表 A：Compress=false（C1 必为 off，M8/不变量 5） ============
		{"A1", func(t *testing.T) {
			// 未压缩 × 命中否 → 保留；禁止压缩（不变量 5：无压缩态出现）。
			e := newMatrixEnv(t, false, false, 0, 0)
			a1 := e.seed("app.log.1", mxFresh)
			e.run()
			assert.FileExists(t, a1)
			assert.NoFileExists(t, a1+gzSuffix)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1"}, e.names())
			e.r.mu.Lock()
			assert.Nil(t, e.r.compressAttempts, "Compress=false：账本恒 nil")
			e.r.mu.Unlock()
			assert.False(t, e.r.compressBusy.Load(), "Compress=false：禁止任何压缩态")
		}},
		{"A2", func(t *testing.T) {
			// 未压缩 × 命中是 → 删除；无压缩动作。
			e := newMatrixEnv(t, false, false, 7, 0)
			e.seed("app.log.1", mxExpired)
			e.run()
			assert.ElementsMatch(t, []string{"app.log"}, e.names(), "命中即删（D3），无 .gz 中间态")
		}},
		{"A3", func(t *testing.T) {
			// 历史遗留 .gz × 命中否 → 保留原样。
			e := newMatrixEnv(t, false, false, 0, 0)
			g1 := e.seedGz("app.log.1.gz", mxFresh)
			e.run()
			assert.Equal(t, []byte("legacy-gz"), readFile(t, g1), ".gz 保留原样（禁止解压/重写）")
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz"}, e.names())
		}},
		{"A4", func(t *testing.T) {
			// 历史遗留 .gz × 命中是 → 删除。
			e := newMatrixEnv(t, false, false, 7, 0)
			e.seedGz("app.log.1.gz", mxExpired)
			e.run()
			assert.ElementsMatch(t, []string{"app.log"}, e.names())
		}},

		// ============ 表 B：Compress=true，C1=off（C3 基线语义） ============
		{"B1", func(t *testing.T) {
			// 未压缩 × 命中否 → 进入待补压 FIFO（每扫描 ≤1，最旧优先）。
			e := newMatrixEnv(t, true, false, 0, 0)
			a1 := e.seed("app.log.1", mxOldest)
			a2 := e.seed("app.log.2", mxOlder)
			a3 := e.seed("app.log.3", mxFresh)
			e.run()
			assert.FileExists(t, a1+gzSuffix, "FIFO 最旧优先获补压")
			assert.Equal(t, []byte("x"), gunzipFile(t, a1+gzSuffix))
			assert.NoFileExists(t, a2+gzSuffix, "每扫描 ≤1：次旧本轮不动")
			assert.NoFileExists(t, a3+gzSuffix, "C1 off：最新同样只是排队（不豁免）")
			assert.True(t, e.r.pendingHint.Load(), "pending=3>0 → 保持置位")
			e.normalizeGzSrc(a1)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz", "app.log.2", "app.log.3"}, e.names())
		}},
		{"B2", func(t *testing.T) {
			// 未压缩 × 命中是 → 删除（禁止先压缩再删；清理先于补压 §3.3-1）。
			e := newMatrixEnv(t, true, false, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			e.run()
			assert.NoFileExists(t, a1, "命中即删")
			assert.NoFileExists(t, a1+gzSuffix, "禁止先压缩再删（不浪费 IO，D3）")
			assert.False(t, e.r.compressBusy.Load())
			assert.False(t, e.r.pendingHint.Load(), "幸存者空 → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log"}, e.names())
		}},
		{"B3", func(t *testing.T) {
			// 在途 × 命中否 → 排除删除 + 占 1 名额；其余照常补压。
			// （"继续压缩至完成"的真实 goroutine 面由 C7r 钉住；本行为白盒
			// rec 构造，清理侧语义 = 精确排除 + keep-1 名额效应。）
			e := newMatrixEnv(t, true, false, 0, 2)
			a1 := e.seed("app.log.1", mxOldest)
			a2 := e.seed("app.log.2", mxFresh)
			i3 := e.seed("app.log.5", mxOlder)
			e.setInflight(i3)
			e.run()
			assert.FileExists(t, i3, "在途 src 排除出删除候选（精确排除，P1-2）")
			assert.NoFileExists(t, a1, "占 1 名额：keep=2-1=1 → 最旧完成态被淘汰")
			assert.FileExists(t, a2+gzSuffix, "幸存未压缩归档照常补压（C1 off）")
			e.normalizeGzSrc(a2)
			assert.ElementsMatch(t, []string{"app.log", "app.log.2.gz", "app.log.5"}, e.names())
		}},
		{"B4", func(t *testing.T) {
			// 在途 × 命中是 → 仍排除删除（既有精确排除优先于清理命中）+ 占名额。
			e := newMatrixEnv(t, true, false, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			i3 := e.seed("app.log.5", mxExpired) // 在途 src 即使过期也不得删
			rec := e.setInflight(i3)
			e.run()
			assert.NoFileExists(t, a1, "非在途过期归档命中即删")
			assert.FileExists(t, i3, "在途 src 过期也精确排除（不变量 2：在途禁止迁移到删除）")
			assert.Equal(t, rec, e.r.compressing.Load(), "无补压发起时在途记录保持")
			assert.False(t, e.r.pendingHint.Load(), "幸存者空 → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.5"}, e.names())
		}},
		{"B5", func(t *testing.T) {
			// 已压缩 .gz × 命中否 → 保留；非候选（.gz 过滤）。
			e := newMatrixEnv(t, true, false, 0, 0)
			g1 := e.seedGz("app.log.1.gz", mxFresh)
			e.run()
			assert.Equal(t, []byte("legacy-gz"), readFile(t, g1))
			assert.False(t, e.r.compressBusy.Load(), ".gz 禁止再压缩")
			assert.False(t, e.r.pendingHint.Load(), ".gz 非候选 → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz"}, e.names())
		}},
		{"B6", func(t *testing.T) {
			// 已压缩 .gz × 命中是 → 删除。
			e := newMatrixEnv(t, true, false, 7, 0)
			e.seedGz("app.log.1.gz", mxExpired)
			e.run()
			assert.ElementsMatch(t, []string{"app.log"}, e.names())
		}},
		{"B7", func(t *testing.T) {
			// 已放弃 × 命中否 → 保留；本进程内禁止再发起补压；账本条目保留。
			e := newMatrixEnv(t, true, false, 0, 0)
			a1 := e.seed("app.log.1", mxOldest)
			a2 := e.seed("app.log.2", mxFresh)
			e.setAbandoned(a1)
			e.run()
			assert.FileExists(t, a1, "已放弃保留（未命中清理）")
			assert.NoFileExists(t, a1+gzSuffix, "已放弃禁止再补压（本进程内，§4.3）")
			assert.Equal(t, CompressMaxAttempts, ledgerCount(e.r, a1), "在集合内的已放弃条目必须保留")
			assert.FileExists(t, a2+gzSuffix, "其余候选照常 FIFO")
			assert.True(t, e.r.pendingHint.Load(), "pending=1（仅 a2 计入）>0")
			e.normalizeGzSrc(a2)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1", "app.log.2.gz"}, e.names())
		}},
		{"B8", func(t *testing.T) {
			// 已放弃 × 命中是 → 删除；账本条目随下轮扫描剪枝。
			e := newMatrixEnv(t, true, false, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			e.setAbandoned(a1)
			e.run()
			assert.NoFileExists(t, a1)
			assert.NoFileExists(t, a1+gzSuffix, "删除优先，无压缩")
			assert.Zero(t, e.ledgerLen(), "键不在幸存者集合 → 剪枝（§4.3）")
			assert.ElementsMatch(t, []string{"app.log"}, e.names())
		}},

		// ============ 表 C：Compress=true，C1=on（延迟压缩全语义） ============
		{"C1r", func(t *testing.T) {
			// 未压缩 × 最新（延迟中）× 命中否 → 保留；排除出候选集、不计入
			// pending（切分直压抑制半句由 T-C1-1 钉住，见文件头覆盖说明）。
			e := newMatrixEnv(t, true, true, 0, 0)
			a1 := e.seed("app.log.1", mxFresh) // 唯一归档 = 全序末元素 = 延迟中
			e.run()
			assert.FileExists(t, a1, "延迟中保留")
			assert.NoFileExists(t, a1+gzSuffix, "延迟中禁止补压（排除出候选集）")
			assert.Equal(t, []byte("x"), readFile(t, a1), "内容原样（tail 可读）")
			assert.False(t, e.r.compressBusy.Load())
			assert.False(t, e.r.pendingHint.Load(),
				"延迟中不计入 pending（候选集口径 §6.3）→ pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.1"}, e.names())
		}},
		{"C2r", func(t *testing.T) {
			// 延迟中 × 命中是 → 删除（D3 不豁免）；删除后次新未压缩归档
			// 下轮扫描自然成为新"延迟中"（无状态推论，零额外动作）。
			e := newMatrixEnv(t, true, true, 7, 0)
			a1 := e.seed("app.log.1", cleanupNow.AddDate(0, 0, -12))
			a2 := e.seed("app.log.2", mxExpired) // 全序最新但同样过期 → 延迟中命中
			e.run()
			assert.NoFileExists(t, a1)
			assert.NoFileExists(t, a2, "延迟中归档命中即删（D3：不豁免清理）")
			assert.NoFileExists(t, a2+gzSuffix)
			assert.ElementsMatch(t, []string{"app.log"}, e.names())
			// 递补阶段：新一轮扫描中次新自然成为新延迟中、更旧者获补压。
			b1 := e.seed("app.log.5", mxOlder)
			b2 := e.seed("app.log.6", mxFresh)
			e.run()
			assert.FileExists(t, b1+gzSuffix, "递补后更旧者照常补压")
			assert.NoFileExists(t, b2+gzSuffix, "新末元素自然承接延迟槽位（无需额外动作）")
			assert.Equal(t, []byte("x"), readFile(t, b2))
		}},
		{"C3r", func(t *testing.T) {
			// 未压缩 × 非最新 × 命中否 → 进入待补压 FIFO。
			e := newMatrixEnv(t, true, true, 0, 0)
			a1 := e.seed("app.log.1", mxOldest)
			a2 := e.seed("app.log.2", mxFresh) // 最新 → 延迟中
			e.run()
			assert.FileExists(t, a1+gzSuffix, "非最新照常补压（FIFO 最旧优先）")
			assert.Equal(t, []byte("x"), gunzipFile(t, a1+gzSuffix))
			assert.NoFileExists(t, a2+gzSuffix, "最新延迟排除")
			assert.True(t, e.r.pendingHint.Load(), "pending=1>0 → 保持置位")
			e.normalizeGzSrc(a1)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz", "app.log.2"}, e.names())
		}},
		{"C4r", func(t *testing.T) {
			// 未压缩 × 非最新 × 命中是 → 删除（禁止先压缩再删）；本轮不参与补压。
			e := newMatrixEnv(t, true, true, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			a2 := e.seed("app.log.2", mxFresh) // 最新未过期 → 延迟中
			e.run()
			assert.NoFileExists(t, a1, "命中即删（清理先于补压）")
			assert.NoFileExists(t, a1+gzSuffix, "禁止先压缩再删")
			assert.FileExists(t, a2, "延迟中未命中 → 保留")
			assert.NoFileExists(t, a2+gzSuffix)
			assert.False(t, e.r.pendingHint.Load(), "幸存者仅延迟中 → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.2"}, e.names())
		}},
		{"C5r", func(t *testing.T) {
			// 在途 × 非最新 × 命中否 → 排除删除 + 占 1 名额；延迟排除作用于
			// 扫描集合末元素（在途 src 已被扫描排除，口径 (a)）。
			e := newMatrixEnv(t, true, true, 0, 2)
			a1 := e.seed("app.log.1", mxOldest)
			a2 := e.seed("app.log.2", mxFresh) // 扫描集合末元素 → 延迟中
			i3 := e.seed("app.log.5", mxOlder)
			rec := e.setInflight(i3)
			e.run()
			assert.FileExists(t, i3, "在途 src 排除删除（不变量 2）")
			assert.NoFileExists(t, a1, "占 1 名额：keep=2-1=1 → 最旧完成态淘汰")
			assert.FileExists(t, a2, "末元素（次新）延迟保留")
			assert.NoFileExists(t, a2+gzSuffix, "延迟排除：唯一幸存者不入候选")
			assert.NoFileExists(t, i3+gzSuffix, "在途 src 禁止被再次发起")
			assert.Equal(t, rec, e.r.compressing.Load(), "无新发起时在途记录保持")
			assert.False(t, e.r.pendingHint.Load(), "延迟中不计 pending → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.2", "app.log.5"}, e.names())
		}},
		{"C6r", func(t *testing.T) {
			// 在途 × 非最新 × 命中是 → 仍排除删除 + 占名额（同 B4，C1 开启态）。
			e := newMatrixEnv(t, true, true, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			i3 := e.seed("app.log.5", mxExpired) // 在途且过期
			a2 := e.seed("app.log.2", mxFresh)   // 未过期最新 → 延迟中
			rec := e.setInflight(i3)
			e.run()
			assert.NoFileExists(t, a1, "非在途过期者命中即删")
			assert.FileExists(t, i3, "在途 src 过期也精确排除")
			assert.FileExists(t, a2)
			assert.NoFileExists(t, a2+gzSuffix, "延迟中排除")
			assert.Equal(t, rec, e.r.compressing.Load())
			assert.False(t, e.r.pendingHint.Load(), "幸存者仅延迟中 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.2", "app.log.5"}, e.names())
		}},
		{"C7r", func(t *testing.T) {
			// 在途 × 中途成为最新（极端保留配置 MaxBackups=1）× 命中任意 →
			// 排除删除 + 占名额；禁止中断（不变量 3：延迟判定仅作用于发起
			// 时刻）；压缩至完成。真实 goroutine + ioCopy 阻塞注入构造
			// "在途中途成为最新"（TestCloseNoNewBacklog 同款模式，零 sleep）。
			e := newMatrixEnv(t, true, true, 0, 1)
			a1 := e.seed("app.log.1", mxOldest)
			x := e.seedData("app.log.2", "in-flight payload", mxFresh)

			release := make(chan struct{})
			oldCopy := ioCopy
			ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
				<-release
				return oldCopy(dst, src)
			}
			defer func() { ioCopy = oldCopy }()
			e.r.compressAsync(x) // 真实发起：rec={x, x.gz} 发布，goroutine 阻塞中
			rec := e.r.compressing.Load()
			require.NotNil(t, rec, "在途记录必须先于 goroutine 发布（NEW-P1-1）")
			require.Equal(t, filepath.Clean(x), rec.src)

			// 阻塞窗口内统一扫描：x（在途，逻辑最新）+ x.gz 精确排除；
			// MaxBackups=1 且名额被在途占用 → keep=0 → 其余完成态归档全删。
			// 注意：阻塞窗口内禁止 compressWg.Wait（在途 goroutine 故意
			// 未收敛，Wait 即死锁）——直调 maintainArchives，放行后再 Wait。
			e.r.maintainArchives()
			assert.NoFileExists(t, a1, "极端保留配置：名额被在途占用 → 完成态归档删除")
			assert.FileExists(t, x, "在途 src 禁止删除（不变量 2）")
			assert.FileExists(t, x+gzSuffix, "在途 .gz 槽位精确排除（半成品受保护）")
			assert.Equal(t, rec, e.r.compressing.Load(),
				"延迟判定/清理判定仅作用于发起时刻：禁止中断在途压缩（不变量 3）")
			assert.True(t, e.r.compressBusy.Load(), "在途保持")

			close(release) // 放行 → 压缩至完成
			e.r.compressWg.Wait()
			assert.Equal(t, []byte("in-flight payload"), gunzipFile(t, x+gzSuffix),
				"在途压缩必须继续至完成且产物完整可还原（C7r 终态）")
			assert.False(t, e.r.compressBusy.Load(), "完成后 busy 复位")
			assert.Nil(t, e.r.compressing.Load(), "完成后在途记录清空")
		}},
		{"C8r", func(t *testing.T) {
			// 已压缩 .gz × 最新 × 命中否 → 保留；"最新豁免"对 .gz 为空操作
			// （S6：禁止解压）；其余未压缩归档全部参与补压 FIFO（不得误判
			// "无候选"）。
			e := newMatrixEnv(t, true, true, 0, 0)
			a1 := e.seed("app.log.1", mxOlder)
			g2 := e.seedGz("app.log.2.gz", mxFresh) // 全序末元素 = .gz（如 C1 关闭期遗留）
			e.run()
			assert.Equal(t, []byte("legacy-gz"), readFile(t, g2), ".gz 最新者保留原样（禁止解压）")
			assert.NoFileExists(t, filepath.Join(e.dir, "app.log.2"), "禁止解压产生未压缩形态")
			assert.FileExists(t, a1+gzSuffix, "豁免对 .gz 为空操作：其余未压缩照常补压")
			assert.True(t, e.r.pendingHint.Load(), "pending=1（a1）>0 → 保持置位")
			e.normalizeGzSrc(a1)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz", "app.log.2.gz"}, e.names())
		}},
		{"C9r", func(t *testing.T) {
			// 已压缩 .gz × 最新 × 命中是 → 删除。
			e := newMatrixEnv(t, true, true, 7, 0)
			a1 := e.seed("app.log.1", cleanupNow.AddDate(0, 0, -12))
			e.seedGz("app.log.2.gz", mxExpired) // 最新但过期
			e.run()
			assert.NoFileExists(t, a1)
			assert.ElementsMatch(t, []string{"app.log"}, e.names(), ".gz 最新者命中即删（D3）")
			assert.False(t, e.r.pendingHint.Load())
		}},
		{"C10r", func(t *testing.T) {
			// 已压缩 .gz × 非最新 × 命中否 → 保留；无压缩动作。
			e := newMatrixEnv(t, true, true, 0, 0)
			g1 := e.seedGz("app.log.1.gz", mxOlder)
			a2 := e.seed("app.log.2", mxFresh) // 最新未压缩 → 延迟中
			e.run()
			assert.Equal(t, []byte("legacy-gz"), readFile(t, g1))
			assert.NoFileExists(t, a2+gzSuffix, "最新延迟中")
			assert.False(t, e.r.compressBusy.Load())
			assert.False(t, e.r.pendingHint.Load(), ".gz 非候选 + 最新延迟 → pending=0 → 清零")
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz", "app.log.2"}, e.names())
		}},
		{"C11r", func(t *testing.T) {
			// 已压缩 .gz × 非最新 × 命中是 → 删除。
			e := newMatrixEnv(t, true, true, 7, 0)
			e.seedGz("app.log.1.gz", mxExpired)
			a2 := e.seed("app.log.2", mxFresh)
			e.run()
			assert.FileExists(t, a2, "未过期延迟中保留")
			assert.ElementsMatch(t, []string{"app.log", "app.log.2"}, e.names())
		}},
		{"C12r", func(t *testing.T) {
			// 已放弃 × 非最新 × 命中否 → 保留；禁止再补压（本进程内）。
			e := newMatrixEnv(t, true, true, 0, 0)
			a1 := e.seed("app.log.1", mxOldest)
			e.setAbandoned(a1)
			a2 := e.seed("app.log.2", mxOlder)
			a3 := e.seed("app.log.3", mxFresh) // 最新 → 延迟中
			e.run()
			assert.FileExists(t, a1)
			assert.NoFileExists(t, a1+gzSuffix, "已放弃禁止再补压")
			assert.Equal(t, CompressMaxAttempts, ledgerCount(e.r, a1), "在集合内条目保留")
			assert.FileExists(t, a2+gzSuffix, "非放弃非最新者照常 FIFO")
			assert.NoFileExists(t, a3+gzSuffix, "最新延迟中")
			e.normalizeGzSrc(a2)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1", "app.log.2.gz", "app.log.3"}, e.names())
		}},
		{"C13r", func(t *testing.T) {
			// 已放弃 × 最新 × 命中否 → 保留；双重排除（延迟中 + 已放弃）。
			e := newMatrixEnv(t, true, true, 0, 0)
			a1 := e.seed("app.log.1", mxOlder)
			a3 := e.seed("app.log.3", mxFresh) // 最新且已放弃
			e.setAbandoned(a3)
			e.run()
			assert.FileExists(t, a3)
			assert.NoFileExists(t, a3+gzSuffix, "双重排除：延迟中 ∧ 已放弃，任一即禁补压")
			assert.Equal(t, CompressMaxAttempts, ledgerCount(e.r, a3), "末元素账本条目保留（在集合内）")
			assert.FileExists(t, a1+gzSuffix, "其余候选不受双重排除者影响（禁误判无候选）")
			e.normalizeGzSrc(a1)
			assert.ElementsMatch(t, []string{"app.log", "app.log.1.gz", "app.log.3"}, e.names())
		}},
		{"C14r", func(t *testing.T) {
			// 已放弃 × 命中是（任意最新属性）→ 删除；账本剪枝。
			e := newMatrixEnv(t, true, true, 7, 0)
			a1 := e.seed("app.log.1", mxExpired)
			e.setAbandoned(a1)
			a2 := e.seed("app.log.2", mxFresh) // 最新延迟中（未过期）
			e.run()
			assert.NoFileExists(t, a1, "已放弃命中即删（D3 不豁免）")
			assert.NoFileExists(t, a1+gzSuffix)
			assert.Zero(t, e.ledgerLen(), "键随删除被下轮扫描剪枝（§4.3）")
			assert.FileExists(t, a2)
			assert.NoFileExists(t, a2+gzSuffix)
			assert.ElementsMatch(t, []string{"app.log", "app.log.2"}, e.names())
		}},
	}

	require.Len(t, rows, 26, "判定表 26 行（A4+B8+C14）必须全量覆盖（A13）")
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		require.False(t, seen[row.id], "行号重复：%s", row.id)
		seen[row.id] = true
		t.Run(row.id, row.fn)
	}
}
