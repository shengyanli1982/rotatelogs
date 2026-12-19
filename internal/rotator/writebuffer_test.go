package rotator

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptWriter 是可编程底层 writer（P2-3 方案 B 测试基座）：前 failRemaining
// 次 Write 仅接受 short 字节并返回 err（short=0 即全失败形态，磁盘满/NFS
// 瞬断的最小模型），此后恢复为全量接受。逐次快照收到的 p 与实际接受数，
// received() 拼接出底层真实消费的字节流——滞留数据完整性断言以它为基准
// （快照防 Flush 部分写前移 copy 改写证据）。
type scriptWriter struct {
	failRemaining int      // 剩余失败次数（每次 Write 递减）
	short         int      // 失败时接受的字节数（0=全失败）
	err           error    // 失败时返回的错误
	writes        [][]byte // 每次底层 Write 收到的 p 快照
	counts        []int    // 每次底层 Write 实际接受字节数（返回值 n）
}

func (sw *scriptWriter) Write(p []byte) (int, error) {
	sw.writes = append(sw.writes, append([]byte(nil), p...))
	if sw.failRemaining > 0 {
		sw.failRemaining--
		n := min(sw.short, len(p))
		sw.counts = append(sw.counts, n)
		return n, sw.err
	}
	sw.counts = append(sw.counts, len(p))
	return len(p), nil
}

// received 拼接底层真实消费的字节流（每次 Write 的 p[:n]）。
func (sw *scriptWriter) received() []byte {
	var out []byte
	for i, w := range sw.writes {
		out = append(out, w[:sw.counts[i]]...)
	}
	return out
}

// shortWriter 违反 io.Writer 契约（返回 n < len(p) 且 err == nil），
// 专测 Flush 的 io.ErrShortWrite 转换分支（bufio 同款）。
type shortWriter struct{ short int }

func (w shortWriter) Write(p []byte) (int, error) { return min(w.short, len(p)), nil }

// newTestBuffer 构造指向 sw 的 64KB 测试缓冲（与生产 New 同款容量）。
func newTestBuffer(sw io.Writer) *writeBuffer {
	return &writeBuffer{w: sw, b: make([]byte, WriteBufferSize)}
}

// TestWriteBufferTransientFlushFailureSelfHeals 钉住 P2-3 方案 B 核心语义：
// 瞬态 flush 失败（0 字节写出）后数据保留在 b[:n]（Buffered 不变），故障
// 恢复后的下一次 Flush 真实重触底层 write，滞留数据完整落盘——这是与
// bufio.Writer sticky error（Flush 首行缓存错误短路、永不重试）的核心差异。
func TestWriteBufferTransientFlushFailureSelfHeals(t *testing.T) {
	sw := &scriptWriter{failRemaining: 1, err: errWriteFailed}
	wb := newTestBuffer(sw)

	data := []byte("hello-p2-3-stranded")
	n, err := wb.Write(data)
	require.NoError(t, err)
	assert.Equal(t, len(data), n)
	assert.Empty(t, sw.writes, "buffered write must not touch the underlying writer")
	require.Equal(t, len(data), wb.Buffered(), "data must sit in the buffer before first flush")

	// 第一次 Flush：瞬态失败（底层 0 字节接受），数据完整保留。
	err = wb.Flush()
	require.ErrorIs(t, err, errWriteFailed)
	assert.Equal(t, len(data), wb.Buffered(), "failed flush must retain all buffered data")

	// 故障恢复（failRemaining 耗尽）后重试：成功且滞留数据逐字节完整落盘。
	require.NoError(t, wb.Flush())
	assert.Zero(t, wb.Buffered())
	assert.Equal(t, data, sw.received(), "stranded data must reach the underlying writer byte-exact")

	// 空缓冲 Flush 为 no-op：不再触底层（心跳稳态形态）。
	writes := len(sw.writes)
	require.NoError(t, wb.Flush())
	assert.Len(t, sw.writes, writes)
}

// TestWriteBufferPartialWriteShiftsRemainder 钉住部分写成功（底层写一半即
// 失败）的前移语义：底层已接受的 m 字节消费掉、剩余 n-m 字节 copy 前移至
// b 首部，Buffered 缩减为剩余量；恢复后的重试从剩余字节起始重写，底层
// 字节流拼接与原写入序列逐字节一致（无重复、无丢失）。
func TestWriteBufferPartialWriteShiftsRemainder(t *testing.T) {
	sw := &scriptWriter{failRemaining: 1, short: 3, err: errWriteFailed}
	wb := newTestBuffer(sw)

	data := []byte("0123456789")
	_, err := wb.Write(data)
	require.NoError(t, err)

	err = wb.Flush()
	require.ErrorIs(t, err, errWriteFailed)
	require.Equal(t, 7, wb.Buffered(), "partially written bytes consumed, remainder shifted to front")

	require.NoError(t, wb.Flush())
	assert.Zero(t, wb.Buffered())
	assert.Equal(t, data, sw.received(), "underlying stream must reassemble the original byte sequence")
	// 部分写仅触底一次失败写 + 一次重试写；重试载荷恰为前移后的剩余 7 字节。
	require.Len(t, sw.writes, 2)
	assert.Equal(t, []byte("3456789"), sw.writes[1], "retry must rewrite exactly the shifted remainder")
}

// TestWriteBufferShortWriteConverted 钉住 io.Writer 契约违规形态（底层返回
// n < len(p) 且 err == nil）的 Flush 语义：转为 io.ErrShortWrite，部分接受
// 字节照常消费、剩余前移（复刻 bufio.Flush 同款分支）。
func TestWriteBufferShortWriteConverted(t *testing.T) {
	wb := newTestBuffer(shortWriter{short: 3})
	_, err := wb.Write([]byte("0123456789"))
	require.NoError(t, err)

	err = wb.Flush()
	require.ErrorIs(t, err, io.ErrShortWrite)
	assert.Equal(t, 7, wb.Buffered(), "accepted bytes consumed, remainder shifted")
}

// TestWriteBufferWriteFastPathPreserved 钉住 bufio.Write 大块直写 fast path
// 的复刻：空缓冲下 p 严格超过缓冲容量 → 整体直写底层（单次 Write、零
// 拷贝）；恰等于容量的 p 整体入缓冲不触底层（循环条件为严格大于，与
// bufio 逐字节同语义——端到端 64KB 满块写路径依赖）。
func TestWriteBufferWriteFastPathPreserved(t *testing.T) {
	sw := &scriptWriter{}
	wb := newTestBuffer(sw)

	payload := make([]byte, WriteBufferSize+100)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	n, err := wb.Write(payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Len(t, sw.writes, 1, "oversized write on empty buffer must go direct in a single underlying Write")
	assert.Equal(t, payload, sw.writes[0], "direct write must pass p verbatim (no copy, no truncation)")
	assert.Zero(t, wb.Buffered())

	// 恰等于容量的写入整体入缓冲、不触底层。
	sw2 := &scriptWriter{}
	wb2 := newTestBuffer(sw2)
	full := make([]byte, WriteBufferSize)
	n, err = wb2.Write(full)
	require.NoError(t, err)
	require.Equal(t, WriteBufferSize, n)
	assert.Empty(t, sw2.writes, "buffer-sized write on empty buffer must stay buffered")
	require.Equal(t, WriteBufferSize, wb2.Buffered())
}

// TestWriteBufferWriteFillsFlushesAndBuffersTail 钉住"缓冲非空 + 超剩余空间"
// 的拷满+flush+尾段入缓冲路径（生产 pump 形态：部分缓冲 + ≤64KB 写 → 一次
// 64KB 满块 write syscall + 小尾段入缓冲）：底层恰收到一次满块写，尾段滞留
// 缓冲由后续 Flush 落盘，底层字节流与写入序列逐字节一致。
func TestWriteBufferWriteFillsFlushesAndBuffersTail(t *testing.T) {
	sw := &scriptWriter{}
	wb := newTestBuffer(sw)

	seed := make([]byte, 100)
	for i := range seed {
		seed[i] = byte(i % 241)
	}
	_, err := wb.Write(seed)
	require.NoError(t, err)
	require.Empty(t, sw.writes)

	// 长度恰为剩余空间 + 50：拷满 64KB → flush（一次满块写）→ 尾段 50B 入缓冲。
	tail := make([]byte, WriteBufferSize-100+50)
	for i := range tail {
		tail[i] = byte(i % 239)
	}
	n, err := wb.Write(tail)
	require.NoError(t, err)
	require.Equal(t, len(tail), n)
	require.Len(t, sw.writes, 1, "fill+flush must produce exactly one full-block underlying write")
	assert.Len(t, sw.writes[0], WriteBufferSize)
	assert.Equal(t, 50, wb.Buffered(), "only the 50-byte tail stays buffered")

	require.NoError(t, wb.Flush())
	want := append(append([]byte{}, seed...), tail...)
	assert.Equal(t, want, sw.received(), "underlying stream must reassemble seed+tail byte-exact")
}

// TestWriteBufferWriteFullFlushFailFast 钉住满缓冲触发 flush 失败的
// fail-fast 语义（与 bufio 一致）：Write 返回已拷入的字节数与错误（未拷
// 尾段不计入）；已拷数据连同既有缓冲数据全部保留（64KB 完整滞留），恢复
// 后一次 Flush 完整落盘。
func TestWriteBufferWriteFullFlushFailFast(t *testing.T) {
	sw := &scriptWriter{failRemaining: 1, err: errWriteFailed}
	wb := newTestBuffer(sw)

	seed := make([]byte, WriteBufferSize-4096)
	_, err := wb.Write(seed)
	require.NoError(t, err)
	require.Empty(t, sw.writes)

	// 超过剩余 4KB 空间 → 拷满 + flush 失败（fail-fast）。
	chunk := make([]byte, 4096+1024)
	for i := range chunk {
		chunk[i] = byte(i % 251)
	}
	n, err := wb.Write(chunk)
	require.ErrorIs(t, err, errWriteFailed)
	require.Equal(t, 4096, n, "only the copied prefix counts as accepted (fail-fast, same as bufio)")
	require.Equal(t, WriteBufferSize, wb.Buffered(), "nothing written: all 64KB must be retained")

	// 恢复后一次 Flush：底层字节流 = seed + chunk 前 4KB（逐字节一致）。
	require.NoError(t, wb.Flush())
	assert.Zero(t, wb.Buffered())
	want := append(append([]byte{}, seed...), chunk[:4096]...)
	assert.Equal(t, want, sw.received())
}

// TestWriteBufferResetReusesBackingArray 钉住 Reset 语义（rotate 步骤 6 缓冲
// 复用）：改指新底层、n 归零；b 底层数组原样复用（零再分配、容量不变），
// 旧数据被覆写而非清理——与 bufio.Reset 等价（调用方须先 Flush 成功）。
func TestWriteBufferResetReusesBackingArray(t *testing.T) {
	sw1 := &scriptWriter{}
	sw2 := &scriptWriter{}
	wb := newTestBuffer(sw1)

	_, err := wb.Write([]byte("first"))
	require.NoError(t, err)
	require.NoError(t, wb.Flush())
	assert.Equal(t, []byte("first"), sw1.received())

	backing := &wb.b[0]
	wb.Reset(sw2)
	assert.Same(t, backing, &wb.b[0], "Reset must reuse the backing array (zero reallocation)")
	assert.Equal(t, WriteBufferSize, len(wb.b))
	assert.Zero(t, wb.Buffered())

	_, err = wb.Write([]byte("second"))
	require.NoError(t, err)
	require.NoError(t, wb.Flush())
	assert.Equal(t, []byte("first"), sw1.received(), "old underlying writer must see no new data")
	assert.Equal(t, []byte("second"), sw2.received(), "new underlying writer must receive post-Reset writes")
}

// ============================================================================
// Rotator 集成层（白盒，构造模式同 TestIdleFlushFailureKeepsClocks）
// ============================================================================

// TestRotatorIdleFlushFailureSelfHeals 钉住 P2-3 方案 B 的 Rotator 级自愈
// 闭环：writeLocked 接受数据（数据在缓冲）→ 心跳 idle flush 瞬态失败
// （数据保留在 writeBuffer）→ 滞留期间续写成功（同缓冲保序追加）→ 底层
// 恢复 → 下次心跳 flush 重写滞留数据成功 → 底层字节流与写入序列逐字节
// 一致。恢复路径经 lastFlushAt 饥饿时钟触发（失败不更新时钟，连续写入
// 不得无限推迟 flush——正是瞬态故障期间持续写入的真实形态）。
func TestRotatorIdleFlushFailureSelfHeals(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "app.log"))
	require.NoError(t, err)
	defer f.Close()

	sw := &scriptWriter{failRemaining: 1, err: errWriteFailed}
	start := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clockPtr, clock := testClock(start)
	r := &Rotator{
		cfg:         Config{Now: clock},
		path:        f.Name(),
		file:        f,
		buf:         newTestBuffer(sw),
		executeAt:   start,
		lastFlushAt: start,
	}

	// 写入被 writeLocked 接受（数据在缓冲，未触底层）。
	_, err = r.Write([]byte("stranded-"))
	require.NoError(t, err)
	assert.Empty(t, sw.writes)

	// 心跳 idle flush：瞬态失败。数据保留在 writeBuffer。
	*clockPtr = start.Add(2 * FlushIdleTimeout)
	r.mu.Lock()
	err = r.maybeFlushIdleLocked(r.now())
	r.mu.Unlock()
	require.ErrorIs(t, err, errWriteFailed)
	r.mu.Lock()
	assert.Equal(t, len("stranded-"), r.buf.Buffered(), "failed idle flush must retain data in writeBuffer")
	r.mu.Unlock()

	// 滞留期间续写成功（fail-fast 仅约束满缓冲路径，小写入照常入缓冲）。
	_, err = r.Write([]byte("appended"))
	require.NoError(t, err)

	// 失败不更新 lastFlushAt → 饥饿时钟仍陈旧；恢复后下次心跳重写
	// b[:n]：滞留 + 续写一次完整落盘。
	r.mu.Lock()
	err = r.maybeFlushIdleLocked(r.now())
	r.mu.Unlock()
	require.NoError(t, err)
	r.mu.Lock()
	assert.Zero(t, r.buf.Buffered())
	r.mu.Unlock()
	assert.Equal(t, []byte("stranded-appended"), sw.received(),
		"stranded and appended data must land byte-exact after recovery")
}

// TestRotatorWriteFullBufferFailFast 钉住 Rotator 级满缓冲 Write 的
// fail-fast 语义与现状（bufio 时代）一致：填充触发 flush 失败 → writeLocked
// 返回错误且 written 只计已接受字节、size 账本同步推进；滞留 64KB 保留，
// 恢复后 flushLocked 一次完整落盘。
func TestRotatorWriteFullBufferFailFast(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "app.log"))
	require.NoError(t, err)
	defer f.Close()

	sw := &scriptWriter{failRemaining: 1, err: errWriteFailed}
	r := &Rotator{
		cfg:  Config{},
		path: f.Name(),
		file: f,
		buf:  newTestBuffer(sw),
	}

	seed := make([]byte, WriteBufferSize-4096)
	_, err = r.Write(seed)
	require.NoError(t, err)

	chunk := make([]byte, 4096+1024)
	for i := range chunk {
		chunk[i] = byte(i % 251)
	}
	n, err := r.Write(chunk)
	require.Error(t, err)
	require.ErrorIs(t, err, errWriteFailed)
	assert.Equal(t, 4096, n, "fail-fast: only the copied prefix is counted")
	// size 账本同步推进（已接受 4096 字节）——与 bufio 时代 writeLocked 语义一致。
	r.mu.Lock()
	assert.Equal(t, int64(WriteBufferSize), r.size)
	assert.Equal(t, WriteBufferSize, r.buf.Buffered())
	r.mu.Unlock()

	// 恢复后终刷：完整 64KB 逐字节落盘。
	r.mu.Lock()
	err = r.flushLocked()
	r.mu.Unlock()
	require.NoError(t, err)
	want := append(append([]byte{}, seed...), chunk[:4096]...)
	assert.Equal(t, want, sw.received())
}
