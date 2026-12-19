package rotator

// stats.go —— C4 统计出口 --stats-file（规格 §6，分册 04，实验性契约 §6.7）：
// 快照结构/锁内值拷贝/锁外派发/JSON v1 序列化/".tmp"+Rename 原子写。
//
// 锁纪律（01 G4/P5，M1 P0 死锁教训的同源红线）：
//   - 锁内（mu）仅 ≤80B 值拷贝快照 + 事件判定分支 + statsWg.Add(1)，
//     0 锁内堆分配、≤1µs（动态载荷 = 5×int64 + string 头 16B + time.Time
//     24B = 80B，Q2/S17 核算口径；version 为编译期常量赋值不计入动态拷贝，
//     新增字段须重新评审预算）；
//   - filepath.Clean、时间格式化、JSON 序列化、文件 IO、go 语句全部锁外
//     （go 语句闭包构造与快照逃逸 ~1–2 allocs 必须归属解锁后语句）；
//   - statsWg 注册协议（规范性，R-CLOSE 防护）：Add(1) 必须在持 mu 段内
//     完成、先于解锁——Close 先获取 mu 置 closed，任何已通过 closed 检查
//     的 Write 必在解锁前完成 Add，Close 的 statsWg.Wait 不可能先于注册
//     返回；CAS 失败方锁外立即配对 Done()。禁止改用 statsWg.Go（其内部
//     Add 发生在 spawn 时点，无法保证先于 Wait）。
//
// 事件模型（D4）：仅切分完成/压缩尝试完成两类事件触发；禁止启动写/周期写/
// 信号写/网络出口；Close 不追加终态快照（§6.2）。skip-if-busy 单并发
// （statsBusy CAS，在途 ≤1、常驻 0、无排队结构 P4），被跳过的中间快照
// 允许丢弃（最新胜出，§6.4）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// statsSnapshot 是事件时刻计数器的一致性视图（规格 §6.3，JSON v1 固定
// 8 字段）。字段声明序即 json.Marshal 输出序（version / timestamp /
// bytes_written / rotations / compress_success / compress_failed /
// compress_pending / current_file），json tag 蛇形命名按规格 §6.3 钉住；
// 字段只追加、禁止改名/改类型/改语义/删除（§6.6，追加时 statsVersion +1）。
// timestamp 语义：UTC RFC3339 秒精度（快照点 .UTC().Truncate(time.Second)
// 为纯值运算，锁内合法；与 --local-time 无关）。current_file 在快照点仅做
// string 头拷贝（共享底层字节），filepath.Clean 规整在锁外写 goroutine 内。
type statsSnapshot struct {
	Version         int64     `json:"version"`
	Timestamp       time.Time `json:"timestamp"`
	BytesWritten    int64     `json:"bytes_written"`
	Rotations       int64     `json:"rotations"`
	CompressSuccess int64     `json:"compress_success"`
	CompressFailed  int64     `json:"compress_failed"`
	CompressPending int64     `json:"compress_pending"`
	CurrentFile     string    `json:"current_file"`
}

// statsSnapshotLocked 在 mu 锁内拷贝计数器一致性视图（"Locked" 后缀纪律，
// 约定调用方持 mu）：3×mu-int64 直读 + 2×atomic.Load + r.path string 头
// 拷贝 + r.now()（尊重 Config.Now 测试注入）。纯值拷贝，0 分配——禁止在此
// 方法内做任何格式化/Clean/序列化/IO（P5，逃逸结论经 V6 -gcflags=-m 实证）。
func (r *Rotator) statsSnapshotLocked() statsSnapshot {
	return statsSnapshot{
		Version:         statsVersion,
		Timestamp:       r.now().UTC().Truncate(time.Second),
		BytesWritten:    r.bytesWritten,
		Rotations:       r.rotations,
		CompressSuccess: r.compressSuccess.Load(),
		CompressFailed:  r.compressFailed.Load(),
		CompressPending: r.compressPending,
		CurrentFile:     r.path,
	}
}

// dispatchStats 派发一份快照到异步写 goroutine（必须在 mu 解锁后调用，
// P5：go 语句闭包逃逸归属锁外）。skip-if-busy（规格 §6.5 第 1 条，G4）：
// statsBusy CAS 失败 → 本事件跳过（已有写在途，禁止排队/禁止计入任何失败
// 计数），锁外立即 statsWg.Done() 配对调用方在持 mu 段内完成的 Add(1)；
// CAS 成功 → 启动瞬态写 goroutine（在途 ≤1、常驻 0）。goroutine 内 defer
// 注册序（LIFO 执行序 = busy 复位先于 Done）：保证 statsWg.Wait 返回时
// busy 必已复位，测试与 Close 侧无"Wait 返回后仍 busy"的观察窗口。
func (r *Rotator) dispatchStats(snap statsSnapshot) {
	if !r.statsBusy.CompareAndSwap(false, true) {
		r.statsWg.Done()
		return
	}
	go func() {
		defer r.statsWg.Done()
		defer r.statsBusy.Store(false)
		r.writeStatsFile(snap)
	}()
}

// dispatchStatsCompressDone 是压缩尝试完成事件点（compress.go goroutine 尾部
// defer 调用，不持 mu）：mu.Lock → 快照拷贝 + statsWg.Add(1)（注册协议：
// Add 在压缩 goroutine 退出即 compressWg Done 之前完成，Close 的
// compressWg.Wait→statsWg.Wait 顺序据此覆盖全部压缩侧派发，规格 §6.5 第
// 4 条/draft-3 F4）→ mu.Unlock → 锁外 dispatchStats。短临界区仅值拷贝，
// 与心跳 flusher 同量级。
func (r *Rotator) dispatchStatsCompressDone() {
	r.mu.Lock()
	snap := r.statsSnapshotLocked()
	r.statsWg.Add(1)
	r.mu.Unlock()
	r.dispatchStats(snap)
}

// writeStatsFile 在写 goroutine 内执行 JSON v1 序列化与原子写（全部锁外，
// 规格 §6.5）：current_file 规整（filepath.Clean，分配允许）→ json.Marshal
// （v1 方案 ≤25 allocs/事件，H8；手写 append 为预算收紧时的条件升级路径
// R-BUD，本版禁止）→ 写 <path>.tmp（O_CREATE|O_TRUNC|O_WRONLY，filePerm=0644
// 与 symlinkTmpSuffix=".tmp" 同值契约复用，跨文件说明见 symlink.go）→
// os.Rename 原子替换。Windows 语义：Rename 覆盖既有目标为 Go 标准库支持
// 语义；读者持句柄导致的替换失败按降级路径处理（verbose 警告+保留旧快照），
// 禁止视为致命。任一环节失败：best-effort 清残留 + r.warnf 恰一行（仅 -v，
// 前缀由 MsgPrefix 提供）；禁止影响主写入流程/退出码；无重试账本，下一
// 事件自然重试。
func (r *Rotator) writeStatsFile(snap statsSnapshot) {
	path := r.cfg.StatsFile
	snap.CurrentFile = filepath.Clean(snap.CurrentFile)
	data, err := json.Marshal(snap)
	if err != nil {
		r.warnf("stats write %s: %v", path, err)
		return
	}
	tmp := path + symlinkTmpSuffix
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, filePerm)
	if err != nil {
		r.warnf("stats write %s: %v", path, err)
		return
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		r.warnf("stats write %s: %v", path, err)
		return
	}
	if err := f.Close(); err != nil {
		r.warnf("stats write %s: %v", path, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		r.warnf("stats write %s: %v", path, err)
	}
}
