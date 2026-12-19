package rotator

import "io"

// writeBuffer 是 Rotator 的自管理写缓冲（P2-3 方案 B，2026-12-19 审计落地），
// 取代 bufio.Writer 消除其 sticky error 缺陷：bufio.Writer.Flush 首行
// `if b.err != nil { return b.err }` 使一次瞬态 flush 失败（磁盘满/NFS 瞬断）
// 之后所有 Flush 恒返回缓存错误、永不重触底层 write，已缓冲的 ≤64KB 数据
// 永久滞留（bufio 无公开 API 读出已缓冲数据，重建 writer 必丢数据）。
//
// 与 bufio.Writer 的语义对照（逐方法）：
//   - Write：复刻 bufio.Write 循环——p 超过剩余空间且缓冲非空时拷满并
//     flush（失败即返回错误，fail-fast 语义与 bufio 一致）；缓冲空时大块
//     直写底层（fast path 保留，端到端 64KB 满块写路径依赖）；尾段拷入
//     缓冲。核心差异：无 sticky error，flush 失败后滞留数据保留在 b[:n]，
//     后续 Write 照常接受数据、Flush 真实重试底层 write。
//   - Flush：写 b[:n] 到 w；部分成功（0 < m < n）时前移剩余未写字节（copy）
//     并缩减 n，全部成功置 n=0。无 sticky err 字段——每次 Flush 都真实
//     重触底层 write，瞬态故障恢复后下一次 Flush 把滞留数据完整写出。
//   - Buffered / Reset：与 bufio 同义。Reset 复用 b 底层数组零再分配
//     （rotate 步骤 6 缓冲复用优化保持），调用方须先 Flush 成功。
//
// 自愈闭环：writeLocked 接受数据（Write 成功，数据在缓冲）→ 心跳
// flushLocked 失败（瞬态）→ 数据保留在 b[:n] → 故障恢复 → 下次心跳
// flushLocked 重写 b[:n] 成功 → 滞留数据完整落盘。Close 终刷与 rotate
// 步骤 1 同理获得恢复窗口。
//
// 并发契约：非并发安全，由 Rotator.mu 保护（与 bufio 时代一致）。
// 0-alloc 契约：全部方法零分配（Write 热路径，r3 防回归基线）。
type writeBuffer struct {
	w io.Writer // 底层写入目标（Rotator 内为 *os.File；测试注入可编程 writer）
	b []byte    // 固定容量缓冲（New/Reset 复用同一底层数组，零再分配）
	n int       // 已填充长度 = 未落盘字节数（含瞬态 flush 失败后的滞留数据）
}

// Write 复刻 bufio.Writer.Write 的循环语义（含缓冲空时大块直写 fast path
// 与缓冲非空时拷满+flush 分支），但无 sticky error：flush 失败即返回已接受
// 字节数与错误（fail-fast，与 bufio 一致），滞留数据保留在 b[:n] 待后续
// Flush 重试。已接受字节数口径与 bufio 相同：拷入缓冲即计入 nn（数据在
// 缓冲即已"接受"，自愈语义下最终必然落盘或随错误显式报告）。
func (wb *writeBuffer) Write(p []byte) (nn int, err error) {
	for len(p) > len(wb.b)-wb.n {
		var n int
		if wb.n == 0 {
			// 缓冲空：大块直写底层，避免拷贝（bufio 同款 fast path）。
			n, err = wb.w.Write(p)
		} else {
			// 缓冲非空：拷满剩余空间并 flush（64KB 满块写路径）。
			n = copy(wb.b[wb.n:], p)
			wb.n += n
			err = wb.Flush()
		}
		nn += n
		p = p[n:]
		if err != nil {
			return nn, err
		}
	}
	// 尾段拷入缓冲。
	n := copy(wb.b[wb.n:], p)
	wb.n += n
	nn += n
	return nn, nil
}

// Flush 写 b[:n] 到底层并清空缓冲。部分成功（0 < m < n）时前移剩余未写
// 字节（copy）并缩减 n——滞留数据保留可重试；全部成功置 n=0。与
// bufio.Writer.Flush 的唯一语义差异：无 sticky err 字段，每次 Flush 都真实
// 重触底层 write（瞬态故障恢复后滞留数据完整落盘）。空缓冲（n=0）为
// no-op，不触底层（心跳稳态形态）。
func (wb *writeBuffer) Flush() error {
	if wb.n == 0 {
		return nil
	}
	m, err := wb.w.Write(wb.b[:wb.n])
	if m < wb.n && err == nil {
		// io.Writer 契约兜底：短写且无错误（bufio 同款转换）。
		err = io.ErrShortWrite
	}
	if err != nil {
		if m > 0 && m < wb.n {
			copy(wb.b[:wb.n-m], wb.b[m:wb.n])
		}
		wb.n -= m
		return err
	}
	wb.n = 0
	return nil
}

// Buffered 返回未落盘字节数（含瞬态 flush 失败后的滞留数据）。
// maybeFlushIdleLocked 的空缓冲守卫消费（no-op 判定）。
func (wb *writeBuffer) Buffered() int { return wb.n }

// Reset 丢弃缓冲内未刷数据并改指新底层（rotate 步骤 6：切分前步骤 1 已
// Flush 成功、缓冲必空，丢弃为纯防御）。b 底层数组原样复用、零再分配，
// 数据不清零（覆写语义）。调用方不得在缓冲非空时调用——未落盘滞留数据
// 将被静默丢弃（生产唯一调用点 rotate 步骤 1 先行 Flush 成功，前提恒成立）。
func (wb *writeBuffer) Reset(w io.Writer) {
	wb.w = w
	wb.n = 0
}
