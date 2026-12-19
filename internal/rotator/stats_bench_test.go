package rotator

// stats_bench_test.go —— C4 统计出口基准族（M3/G6，分册 05 §4；性能契约
// 01 G1/G3/G4 载体）。
//
// 测量纪律（承接 bench_test.go L3-34 与 01 §3，强制）：
//   - setup 后一律 b.ResetTimer()；逐轮拆卸落在 b.StopTimer() 窗口内；
//     固定时钟/预生成数据置于计时窗外；-benchmem 由调用侧必开。
//   - allocs/op、B/op 为确定性硬指标（跨平台语义，审计 §0.1 实证 windows
//     与 darwin allocs 逐位一致）；ns/op 禁止跨平台外推绝对阈值（P9），
//     A/B 结论仅同机同进程紧邻交替（runABAlternating，gate-5 消费）。
//   - 增长型基准周期性 truncate/重建，稳态磁盘占用 <10MB（规则 9）。
//
// 口径总览：
//   - BenchmarkWriteWithStats：C4 开启态 Write 热路径（非切分稳态，100B
//     ProdGuards 同构口径）——allocs/op=0、B/op=0 硬断言（G1："Write 热路径
//     allocs=0 契约不因 C4 改变"），以 ReadMemStats 原始差额断言（StopTimer
//     窗拆卸 benchTruncateActive 为零分配路径：Flush/Truncate/锁均不分配；
//     固定时钟下心跳 flusher 恒 no-op 零分配）。ns 对 BenchmarkWrite 基线
//     同进程 A/B 中位回归 ≤5% 属 gate-5 第二层（Unix 同机 runner，本基准
//     不内置 A/B harness——ns 数值仅作同机参考，Windows 上不作验收依据，
//     Runbook §2）。
//   - BenchmarkStatsSnapshot/Disabled：禁用态事件点单分支短路（G3 关闭态
//     三零之 0 分配载体，V8：0 B/op、0 allocs/op 硬断言 + goroutine Δ=0；
//     纯内存轮，跨平台可执行）。
//   - BenchmarkStatsSnapshot/Enabled：开启态事件全路径（锁内快照+Add(1) →
//     锁外 dispatchStats → 写 goroutine json.Marshal+原子写 → statsWg.Wait
//     逐 op 收敛，在途 ≤1 稳态可重复口径）——≤25 allocs/事件（v1
//     json.Marshal，H8/Q2/S17）；每 op ".tmp"+Rename 文件系统轮，Windows
//     Skip 沿用既有先例（Runbook §2），数值断言归 T-M3-7/gate-5（Unix）。
//   - BenchmarkStatsSnapshot/LockedSection：锁内值拷贝段单独计时（≤80B
//     动态载荷拷贝 + 事件判定分支，01 G4"锁内段 ≤1µs 同机相对"载体；
//     纯内存轮跨平台可执行，预期 0 allocs——快照构造无锁内堆分配的运行期
//     佐证，逃逸结论以 -gcflags=-m 为准（V6））。

import (
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// benchStatsSink 是锁内段基准的防死代码消除包级汇（bench_test.go 的
// formatName sink 同款模式）。
var benchStatsSink statsSnapshot

// BenchmarkWriteWithStats 度量 C4 开启态 Write 热路径单 op 成本（G1，
// BenchmarkWrite/100B-ProdGuards 同构口径 + StatsFile 启用）：非切分稳态下
// C4 在 Write 路径的增量 = 解锁段一次 statsEventPending 布尔读取（恒 false，
// 事件点仅 StatsFile!="" 置位），allocs/op=0、B/op=0 为跨平台硬断言。
// 断言口径：ReadMemStats 原始差额的每 op 整除值（与 -benchmem 报告列同款
// 整除语义）——热路径任何随 N 增长的分配必被检出；差额中至多含 StopTimer
// 拆卸窗与框架计时簿记的一次性常数噪声（框架报告列本就将拆卸窗排除在
// 计量语义之外）。Close 经 defer 兜底（b.Fatal 的 Goexit 路径同样收敛句柄，
// 防 TempDir 清理失败噪声）。
// Windows Skip 沿用 BenchmarkWrite 先例（Runbook §2"Windows 本机禁止作为
// 验收依据"清单项，调研 G2 债的根因实证：O_APPEND 句柄仅持 FILE_APPEND_DATA，
// benchTruncateActive 的 SetEndOfFile 需 FILE_WRITE_DATA → Access denied）；
// 开启态 Write 0-alloc 的 Windows 本地硬断言由 TestStatsDisabledZeroCost/
// zero-alloc-write-path 的 enabled-non-event-path 轮（testing.AllocsPerRun，
// 跨平台）承担，本基准的 allocs 硬断言在 Unix/gate-5 执行。
func BenchmarkWriteWithStats(b *testing.B) {
	benchSkipWindowsFS(b, "文件系统依赖基准（BenchmarkWrite 同族，Windows O_APPEND Truncate Access denied，调研 G2 债），沿用既有 Skip 先例；allocs=0 Windows 证据见 TestStatsDisabledZeroCost")
	dir := b.TempDir()
	r := benchNew(b, Config{
		Pattern:      filepath.Join(dir, "app-%Y-%m-%d.log"),
		MaxSize:      100 << 20,
		RotationTime: 24 * time.Hour,
		StatsFile:    filepath.Join(dir, "stats.json"),
		Now:          benchFixedNow,
	})
	defer r.Close()
	line := make([]byte, 100)
	copy(line, benchLogData(1))

	var m0, m1 runtime.MemStats
	b.ReportAllocs()
	runtime.ReadMemStats(&m0)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i%4096 == 0 {
			b.StopTimer()
			benchTruncateActive(b, r) // 零分配拆卸（Flush/Truncate/锁），磁盘 ≤410KB
			b.StartTimer()
		}
		if _, err := r.Write(line); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	runtime.ReadMemStats(&m1)
	dMallocs := m1.Mallocs - m0.Mallocs
	dBytes := m1.TotalAlloc - m0.TotalAlloc
	if dMallocs/uint64(b.N) != 0 || dBytes/uint64(b.N) != 0 {
		b.Fatalf("C4 开启态 Write 热路径必须 allocs/op=0、B/op=0（G1 硬断言），实测 +%d mallocs / +%d B（N=%d，每 op 整除口径）",
			dMallocs, dBytes, b.N)
	}
}

// BenchmarkStatsSnapshot 度量 C4 快照机制三态（G3/G4，口径见文件头）：
// Disabled（V8 载体，跨平台 0 allocs 硬断言）、Enabled（事件全路径，
// Windows Skip）、LockedSection（锁内值拷贝段单独计时，跨平台）。
func BenchmarkStatsSnapshot(b *testing.B) {
	b.Run("Disabled", func(b *testing.B) {
		dir := b.TempDir()
		r := benchNew(b, Config{
			Pattern: filepath.Join(dir, "app.log"),
			MaxSize: int64(1) << 40,
			Now:     benchFixedNow, // StatsFile 零值 = 禁用
		})
		defer r.Close()
		base := runtime.NumGoroutine()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// 与 Write 解锁段/事件点同形的禁用态分支：单分支短路恒不进入
			// 快照/派发（statsEventPending 仅 StatsFile!="" 时置位）。
			r.mu.Lock()
			if r.statsEventPending {
				snap := r.statsSnapshotLocked()
				r.statsWg.Add(1)
				r.mu.Unlock()
				r.dispatchStats(snap)
			} else {
				r.mu.Unlock()
			}
		}
		b.StopTimer()
		if d := runtime.NumGoroutine() - base; d != 0 {
			b.Fatalf("禁用态 goroutine Δ 必须为 0（G3 三零），实测 %+d", d)
		}
	})

	b.Run("Enabled", func(b *testing.B) {
		benchSkipWindowsFS(b, "Enabled 文件系统轮（每 op .tmp+Rename 原子写），Unix 执行（Runbook §2）；≤25 allocs/事件数值断言归 T-M3-7/gate-5")
		dir := b.TempDir()
		r := benchNew(b, Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   int64(1) << 40,
			StatsFile: filepath.Join(dir, "stats.json"),
			Now:       benchFixedNow,
		})
		defer r.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// 事件全路径：锁内快照+Add(1)（注册协议）→ 锁外派发 → 写
			// goroutine（Marshal+tmp+Rename）→ 逐 op Wait 收敛（busy 复位
			// 先于 Done，下一 op 恒可派发，零 skip 稳态；磁盘零增长——
			// 同一文件反复原子替换）。
			r.mu.Lock()
			snap := r.statsSnapshotLocked()
			r.statsWg.Add(1)
			r.mu.Unlock()
			r.dispatchStats(snap)
			r.statsWg.Wait()
		}
		b.StopTimer()
	})

	b.Run("LockedSection", func(b *testing.B) {
		dir := b.TempDir()
		r := benchNew(b, Config{
			Pattern:   filepath.Join(dir, "app.log"),
			MaxSize:   int64(1) << 40,
			StatsFile: filepath.Join(dir, "stats.json"),
			Now:       benchFixedNow,
		})
		defer r.Close()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// 锁内值拷贝段（G4：≤80B 动态载荷、0 锁内堆分配、≤1µs 同机
			// 相对上界的单独计时载体）；ns 数值仅同机参考（P9）。
			r.mu.Lock()
			benchStatsSink = r.statsSnapshotLocked()
			r.mu.Unlock()
		}
		b.StopTimer()
	})
}
