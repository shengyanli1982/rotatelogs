package rotator

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// compressRecord 是压缩在途记录的不可变小结构（NEW-P1-1）：src 为在途压缩
// 源文件，gz 为 createGzFile 确定的精确 .gz 目标名（序号探测结果，可为
// src.gz 或 src.N.gz）。经 atomic.Pointer 以 copy-on-write 语义整体发布：
// 每次 Store 均为新对象、发布后字段不再改写，读端（cleanup）无锁安全。
type compressRecord struct {
	src string
	gz  string
}

// ioCopy 是 io.Copy 的包级注入点（P2-B 测试）：生产恒等 io.Copy，仅测试
// 经替换注入 panic，钉住压缩中途不可恢复异常时半成品 .gz 的清理契约。
// 并发边界（2026-11-16 审查 P3-2）：包级 var 的测试替换依赖同包测试默认
// 串行——全仓测试零 t.Parallel()（internal/ 与 cmd/ 均无并行测试），
// swap→触发→restore 的窗口内不存在并发读取；未来引入并行测试时必须
// 约束本注入点的替换窗口（如 swap 系列专用串行门控），否则 swap 写入与
// 压缩 goroutine 的并发读取构成数据竞争。
var ioCopy = io.Copy

// compressAsync 异步压缩已切分的旧文件（§4.4）：skip-if-busy——已有压缩在途时
// 直接跳过本次、不排队，同一时刻最多 1 个压缩 goroutine（compressBusy CAS，D5）。
// 仅由 rotate 对已关闭的旧文件调用，天然不压缩当前活跃文件；
// 任何失败/panic 仅 Verbose 报告，禁止影响主写入流程（§4.8/§11）。
//
// 产物定名同步完成（NEW-P1-1）：打开源文件与 createGzFile 的 O_EXCL 序号探测
// 均为快速元数据操作，在启动流式 goroutine 前于本函数内执行，使精确
// {src, gz} 记录先于 goroutine 发布。由此 cleanup（rotate 步骤 9）读到的
// 在途记录恒为精确排除集，无需按 ".N.gz" 名字家族猜测豁免——家族豁免会
// 连带保护已完成的历史归档，固定名+压缩+MaxBackups 模式下 cleanup 永久
// 空转、归档数无界增长（违反 §14.1-5"最多 N 个"）。
func (r *Rotator) compressAsync(path string) {
	if !r.compressBusy.CompareAndSwap(false, true) {
		// C3 置位点 b（规格 §4.2 H1/S10）：skip-if-busy 留下未压缩归档，
		// 置位待补压提示供下一次切分的统一扫描补偿（跳过不是压缩尝试：
		// 不记账、不派发失败事件；既有 warning 文本不变，§4.5 第一行）。
		r.pendingHint.Store(true)
		r.warnf("compress busy, skipping %s", path)
		return
	}
	src, dst, err := openCompressPair(path)
	if err != nil {
		r.compressBusy.Store(false)
		// C4 计数（规格 §6.3）：openCompressPair 失败计 1 次 failed（M1 已
		// 将其纳入账本记账，口径一致）；atomic 累计点与账本同点布设，本分支
		// 为同步路径（调用方持 mu），atomic RMW 无需锁（低频失败出口，G1
		// 禁令仅约束 Write 非切分路径）。skip-if-busy（上方 CAS 失败分支）
		// 不是压缩尝试：不计 failed。
		r.compressFailed.Add(1)
		// C3 置位点 c（失败出口全覆盖）：打开/定名失败同样留下未压缩
		// 归档，记账+置位；旧 "compress %s: %v" 行由 §4.5 retry/give-up
		// 两格式取代（D1 默认修复例外范围）。
		// P0-1 锁纪律（2026-12-19 审查修复）：本分支是同步路径，mu 已由
		// 调用方持有（rotate 步骤 8 锁内直压 / compressBacklog 步骤 ④
		// 锁内补压），禁止调用 noteCompressFailure——其内部无条件 mu.Lock
		// 在锁内重入非可重入 mutex 即自死锁（运行期 goroutine 栈实证）。
		// 记账走 noteFailureLedgerLocked（约定调用方持 mu）；§4.5 格式
		// warnf 锁内输出（与 rotate 步骤 7 及本函数 skip-if-busy 分支的
		// 既有锁内 warnf 模式一致）；pendingHint.Store 为 atomic，无需锁。
		n := r.noteFailureLedgerLocked(path, err)
		r.warnCompressAttempt(path, err, n)
		r.pendingHint.Store(true)
		// C4 压缩尝试完成事件（失败出口，规格 §6.2）：本分支在 Write 持锁段
		// 内执行（P0-1 锁上下文，同上方记账注释），置锁内标记由 Write 解锁
		// 后派发（S16 时序；快照经同一 mu 临界区，必见上方 failed 计数）。
		// 仅 StatsFile!="" 时置位（关闭态零写入，G3）。
		if r.cfg.StatsFile != "" {
			r.statsEventPending = true
		}
		return
	}
	// 在途记录先于 goroutine 启动写入：rotate 内步骤 8→9 同 goroutine 顺序执行，
	// cleanup 读到的一定是完整精确状态（跳过 skip 路径——busy 时既有记录
	// 属于在途压缩，不得覆盖）。
	r.compressing.Store(&compressRecord{
		src: filepath.Clean(path),
		gz:  filepath.Clean(dst.Name()),
	})
	r.compressWg.Go(func() {
		// C4 压缩完成事件（规格 §6.2：成功/失败/放弃判定后均派发）：注册为
		// 第一个 defer → LIFO 末位执行（分册 04 §2 步骤 4"goroutine 尾部"），
		// 覆盖正常出口与 panic 兜底出口，且快照必已见到本次尝试的
		// compressSuccess/Failed 累计。内部 statsWg.Add(1) 在持 mu 段完成、
		// 先于本 goroutine 退出（= compressWg Done）——注册协议保证 Close 的
		// compressWg.Wait→statsWg.Wait 顺序覆盖全部压缩侧派发（R-CLOSE）。
		// 条件注册：关闭态（StatsFile==""）零 defer 注册、单分支短路（G3）。
		if r.cfg.StatsFile != "" {
			defer r.dispatchStatsCompressDone()
		}
		defer r.compressBusy.Store(false)
		defer r.compressing.Store(nil)
		defer func() {
			if p := recover(); p != nil {
				// P2-B（2026-11-16 审计）：panic 路径兜底清理半成品 .gz——
				// compressStream 的错误路径清理（os.Remove(dst.Name())）被
				// panic 跳过，半截产物以正常归档名残留（损坏的 gzip 流成为
				// 清理候选）。此刻 dst 已由 defer 链先行 Close，按路径删除
				// 不受影响；best-effort：Remove 失败仅追加警告，不掩盖
				// panic 消息。成功路径不走本分支，完整产物不动。
				if rmErr := os.Remove(dst.Name()); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					r.warnf("compress panic cleanup %s: %v", dst.Name(), rmErr)
				}
				r.warnf("compress panic %s: %v", path, p)
				// C3 置位点 c（panic 兜底出口）：panic 留下未压缩源归档，
				// 与其余失败出口一致记账+置位（规格 §4.3 计数口径含 panic
				// 兜底）；retry/give-up 行以 panic 值为底层错误文本。
				// C4 计数：panic 兜底同样计 1 次 failed（与账本记账同点）。
				r.compressFailed.Add(1)
				r.noteCompressFailure(path, fmt.Errorf("panic: %v", p))
			}
		}()
		// panic 路径兜底关闭 src，避免 io.Copy/gz.Close 区间 panic 时 src fd
		// 泄漏。幂等——正常/错误路径 compressStream 体内已关闭 src（Windows
		// 删源语义要求先关后删，见 compressStream 注释），此处重复 Close 返回
		// os.ErrClosed，刻意忽略（不传播、不 panic——与下方 dst.Close 的
		// OBS-N2 同款模式）。
		defer src.Close()
		// OBS-N2：panic 路径兜底关闭 dst，避免 io.Copy/gz.Close 区间 panic 时
		// dst fd 泄漏。幂等——正常路径 compressStream 体内已 Close(dst)，此处重复
		// Close 返回 os.ErrClosed，刻意忽略（不传播、不 panic）。
		defer dst.Close()
		if err := compressStream(path, src, dst, r.warnf); err != nil {
			// C3 置位点 c（compressStream 失败出口）：记账+置位，旧
			// "compress %s: %v" 行由 §4.5 retry/give-up 两格式取代。
			// C4 计数：失败出口 Add(1) 与账本记账同点（goroutine 锁外，
			// atomic——Windows 句柄债下 Remove(src) 失败同样经本出口计入）。
			r.compressFailed.Add(1)
			r.noteCompressFailure(path, err)
		} else {
			// C4 计数（规格 §6.3）：成功路径（compressStream 返回 nil 后）
			// Add(1)，goroutine 锁外 atomic（直压+补压合计，禁止进入 Write）。
			r.compressSuccess.Add(1)
		}
	})
}

// noteFailureLedgerLocked 将一次压缩失败登记入重试账本并返回该归档的累计
// 失败次数 n（C3，规格 §4.3；P0-1 自 noteCompressFailure 锁内段提取）。
// 约定调用方已持 mu（"Locked" 后缀纪律，同 flushLocked/maybeFlushIdleLocked）
// ——同步失败分支（compressAsync 的 openCompressPair 失败出口，mu 已由
// rotate 持有）与 goroutine 侧封装（noteCompressFailure）共用同一账本逻辑，
// 消除锁内再次 mu.Lock 的非可重入自死锁。
//
// 锁内动作仅记账：懒创建（唯一 make 点，健康态 nil，P3）→ 以
// filepath.Dir/Base 分解构造 archiveKey（S11 复合键，与 archiveFile.ledgerKey
// 同构、两侧键空间恒一致）→ 计数 +1 → 返回累计 n。本函数不做 IO/verbose
// 输出——§4.5 格式输出由调用方经 warnCompressAttempt 按各自锁上下文执行；
// err 不由本函数消费（保留参数与 noteCompressFailure 调用形状对齐），
// 仅供调用方输出底层错误文本。
func (r *Rotator) noteFailureLedgerLocked(path string, err error) int {
	if r.compressAttempts == nil {
		r.compressAttempts = make(map[archiveKey]int)
	}
	key := archiveKey{dir: filepath.Dir(path), name: filepath.Base(path)}
	r.compressAttempts[key]++
	return r.compressAttempts[key]
}

// warnCompressAttempt 按累计失败次数 n 输出 §4.5 两格式之一（格式字面唯一
// 来源，同步/goroutine 两类失败出口共用，保证 retry/give-up 行逐字一致）：
// n < 上限 → retry 行；n ≥ 上限 → give up 行（该归档成为"已放弃归档"：
// 本进程生命周期内补压候选判定排除之，重启账本清空自然恢复，D2）。
// warnf 不触碰 mu 保护状态，锁内锁外均可调用：同步失败分支锁内输出
// （与 rotate 步骤 7 既有锁内 warnf 模式一致），goroutine 侧锁外输出
// （P5 纪律）。
func (r *Rotator) warnCompressAttempt(path string, err error, n int) {
	if n >= CompressMaxAttempts {
		r.warnf("compress give up %s after %d attempts: %v", path, CompressMaxAttempts, err)
	} else {
		r.warnf("compress retry %s (attempt %d/%d): %v", path, n, CompressMaxAttempts, err)
	}
}

// noteCompressFailure 登记一次压缩失败并置位积压提示（C3，规格 §4.2 置位点
// c / §4.3 有界重试账本 / §4.5 格式契约）——goroutine 侧封装，仅限**不持
// mu** 的压缩 goroutine 调用（compressStream 返回 err、panic 兜底两出口）。
//
// 同步分支锁上下文（P0-1，2026-12-19 审查修复）：本方法内部无条件获取 mu
// 且 mu 非可重入——compressAsync 的同步失败分支（openCompressPair 失败）
// 在 rotate 步骤 8 / compressBacklog 步骤 ④ 持有的 mu 临界区内执行，调用
// 本方法即锁内重入自死锁（运行期 goroutine 栈实证：阻塞于本方法←
// compressAsync，违反 D1"绝不阻塞数据通路"）。该同步分支因此改经
// noteFailureLedgerLocked（锁内记账）+ warnCompressAttempt（锁内输出）+
// pendingHint.Store(true)（atomic 无需锁），见 compressAsync 内注释。
//
// mu 临界区仅账本记账（noteFailureLedgerLocked：懒创建 → archiveKey 归一
// → 计数 +1 → 返回累计 n）；goroutine 侧禁止锁内 IO/verbose 输出（P5
// 纪律）——锁外经 warnCompressAttempt 输出 §4.5 两格式（n<上限 → retry；
// n≥上限 → give up）并 pendingHint.Store(true)（atomic，置位方不持 mu）。
// 成功路径不计账、不清账——已压缩源的条目由下一次统一扫描剪枝移除
// （源已不在扫描集合，§4.3）。skip-if-busy 不经本方法（置位点 b 直接置位）。
func (r *Rotator) noteCompressFailure(path string, err error) {
	r.mu.Lock()
	n := r.noteFailureLedgerLocked(path, err)
	r.mu.Unlock()
	r.warnCompressAttempt(path, err, n)
	r.pendingHint.Store(true)
}

// openCompressPair 打开源文件并以 createGzFile 原子创建不冲突的 .gz 产物
// （定名阶段，无数据 I/O）。任一环节失败时清理已打开句柄、不留半成品 .gz。
func openCompressPair(path string) (src, dst *os.File, err error) {
	src, err = os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	dst, err = createGzFile(path)
	if err != nil {
		src.Close()
		return nil, nil, err
	}
	return src, dst, nil
}

// compressStream 将 src 流式 gzip 写入已定名的 dst（固定内存，与文件大小
// 无关），全部成功后删除源文件 path；任一环节失败删除残缺 .gz 后返回 error。
// src/dst 句柄均在本函数内关闭：Windows 删除语义要求删源前先关闭 src——
// Go os.Open 句柄不带 FILE_SHARE_DELETE，src 未关闭时下方 os.Remove(path)
// 必失败（ERROR_SHARING_VIOLATION）；Unix unlink 不受打开句柄影响，先行
// 关闭无行为差异。
// D6（2026-12-19 审计）：残缺 .gz 清理失败不再静默——与 panic 兜底出口
// 对称（ErrNotExist 除外），经 warnf 追加警告，半截产物泄漏对用户可见。
// warnf 承接 r.warnf 方法值（goroutine 侧锁外输出，P5 纪律），可为 nil
// （bench/不关心警告的调用方），nil 时不输出。
func compressStream(path string, src, dst *os.File, warnf func(format string, args ...any)) error {
	gz := gzip.NewWriter(dst)
	_, err := ioCopy(gz, src)
	if err == nil {
		err = gz.Close()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	// 删源前关闭 src（Windows 句柄语义，见函数注释）；serr 并入 err：err 已
	// 置位则丢弃（与上方 dst.Close 同款模式）。panic 路径不经过此处，由
	// compressAsync 的 defer src.Close() 兜底。
	if serr := src.Close(); err == nil {
		err = serr
	}
	if err != nil {
		if rmErr := os.Remove(dst.Name()); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && warnf != nil {
			warnf("compress cleanup %s: %v", dst.Name(), rmErr)
		}
		return err
	}
	return os.Remove(path)
}

// createGzFile 以 O_CREATE|O_EXCL 原子创建不冲突的 .gz 产物：path.gz 被占用
// （固定文件名模式下压缩删源后名字被重用）时按序号探测 path.1.gz、path.2.gz…，
// 绝不静默覆盖既有归档；".N.gz" 形式可被清理的 D4 ".[0-9]*" 变体匹配。
func createGzFile(path string) (*os.File, error) {
	for i := 0; ; i++ {
		candidate := path + gzSuffix
		if i > 0 {
			candidate = fmt.Sprintf("%s%s%d%s", path, seqSeparator, i, gzSuffix)
		}
		f, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf(MsgPrefix+"create %s: %w", candidate, err)
		}
	}
}
