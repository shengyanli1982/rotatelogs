package rotator

// backlog_bench_test.go —— C3 压缩积压补偿基准族（M1/G6，分册 05 §4；
// 性能契约 01 G2/G5 载体）。
//
// 测量纪律（承接 bench_test.go L3-34 与 01 §3，强制）：
//   - setup 后一律 b.ResetTimer()；逐轮拆卸（Wait/删除/重建）落在
//     b.StopTimer() 窗口内；固定时钟/预生成数据置于计时窗外；-benchmem
//     由调用侧必开；ns A/B 结论仅同机同进程（runABAlternating，gate-5 消费）。
//   - allocs/op、B/op 为确定性硬指标（跨平台语义）；ns/op 禁止跨平台外推（P9）。
//   - 增长型基准周期性拆卸，稳态磁盘占用 <10MB（规则 9）。
//   - 文件系统依赖基准 Windows Skip（沿用 BenchmarkRotate 先例，调研 G2/G1
//     既有债：rotate 矩阵依赖 symlink 语义、压缩成功路径在 Windows 以
//     Remove(src) 句柄债收尾——基准 Skip 属既有债口径，非新测试反模式；
//     新功能单元测试双平台真绿禁 Skip，见 backlog_test.go）。
//   - Windows 本地验收 = go vet 编译通过（Runbook T-M1-6 卡）；运行与数值
//     断言（Healthy Δallocs=0/扫描=0；Backlog 选择 Δallocs=0；
//     CompressBackpressure 与直压一致）归 T-M1-7 [Unix]。
//
// 口径总览：
//   - BenchmarkRotateBackpressure/Healthy：pendingHint 清零健康态 rotate——
//     零新增扫描白盒断言（G2"仅 --compress 无清理健康态扫描=0"）+ Δallocs=0
//     （对照面 = BenchmarkRotate/Bare 同构 rotate 机械）；
//   - BenchmarkRotateBackpressure/Backlog-N10|N100|N1000：预置 N 个未压缩
//     归档 + 失败账本（含已放弃条目与待剪枝陈旧条目）——每 op 直调
//     maintainArchives（扫描+剪枝+O(N) min 选择+发起），busy 预置使发起
//     经 CAS skip 收敛为零突变可重复口径（对齐 BenchmarkCleanup Scan-N*）；
//   - BenchmarkCompressBackpressure/Direct|Backlog：补压入口 vs 直压入口
//     同体量全路径（发起→gzip→落盘→Wait），复用 BenchmarkCompressStream
//     数据口径 + b.SetBytes；瞬态压缩缓冲（32KB scratch + flate 态）两侧
//     一致（G5），Backlog 侧含发起机制的 O(1) 增量（快照单遍 + path() 1 次
//     Join，02 §1 步骤 6.4 认可的真正发起时点成本）。

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// benchSkipWindowsFS 是文件系统依赖基准的 Windows Skip（既有先例口径）。
func benchSkipWindowsFS(b *testing.B, reason string) {
	b.Helper()
	if runtime.GOOS == "windows" {
		b.Skip(reason)
	}
}

// BenchmarkRotateBackpressure 度量 C3 门控对 rotate 路径的边际成本（G2）：
//   - Healthy：pendingHint 清零健康态（首扫完成后），仅 --compress 无清理——
//     每 op 直调 rotate（持 mu，BenchmarkRotate 同纪律），白盒断言全程零新增
//     扫描（archiveScanCount 实例字段不动 = 门控生效）；拆卸（Wait+删 .gz）入
//     StopTimer 窗，振荡稳态（app.log ↔ app.log.1，探测深度 ≤2）磁盘 <1MB。
//     Δallocs=0 的 A/B 对照 = rotateLegacy（gate-5 runABAlternating 消费）。
//   - Backlog-N10|N100|N1000：积压态补压选择+账本剪枝成本（MaxBackups=0 →
//     sorted=false → O(N) min 分支，选择 Δallocs=0 目标面）；busy 预置使
//     compressAsync 走 CAS skip（零文件突变、零 goroutine、完全可重复），
//     账本预置 N/10 条已放弃条目（在集合内，稳态保留）+1 条陈旧条目
//     （首 op 剪除后稳态零删除）——每 op 全链路 = 统一扫描（既有口径
//     ~3 alloc/文件）+ 剪枝（零分配线性比对）+ 选择（零分配）。
func BenchmarkRotateBackpressure(b *testing.B) {
	benchSkipWindowsFS(b, "文件系统依赖基准（压缩成功路径 Windows Remove(src) 句柄债，调研 G1/G2），沿用 BenchmarkRotate Skip 先例")

	b.Run("Healthy", func(b *testing.B) {
		dir := b.TempDir()
		cfg := Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  int64(1) << 40,
			Compress: true,
			Now:      benchFixedNow,
		}
		r := benchNew(b, cfg)
		// 启动首扫（计时窗外）：第一次 rotate 消费 New 置位（置位点 a），
		// 无积压 → pending=0 → 清零；随后进入健康态。
		r.mu.Lock()
		old := r.path
		if err := r.rotate(); err != nil {
			r.mu.Unlock()
			b.Fatal(err)
		}
		r.mu.Unlock()
		r.compressWg.Wait()
		if err := os.Remove(old + gzSuffix); err != nil {
			b.Fatalf("setup teardown remove gz: %v", err)
		}
		if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
			b.Fatalf("setup teardown remove old: %v", err)
		}
		if r.pendingHint.Load() {
			b.Fatal("健康态前置不成立：首扫后 pendingHint 必须已清零")
		}

		base := r.archiveScanCount
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r.mu.Lock()
			old = r.path
			err := r.rotate()
			r.mu.Unlock()
			if err != nil {
				b.Fatal(err)
			}
			if r.archiveScanCount != base {
				b.Fatalf("健康态 rotate 必须零新增扫描（G2 承诺），扫描计数 %d→%d", base, r.archiveScanCount)
			}
			b.StopTimer()
			r.compressWg.Wait()
			if err := os.Remove(old + gzSuffix); err != nil && !os.IsNotExist(err) {
				b.Fatalf("teardown remove gz: %v", err)
			}
			if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
				b.Fatalf("teardown remove old: %v", err)
			}
			if r.pendingHint.Load() {
				// Unix 成功路径不会重置；防御性归一保证基准稳态（Windows
				// 已 Skip，此分支生产不可达）。
				r.pendingHint.Store(false)
			}
			b.StartTimer()
		}
		b.StopTimer()
		if r.archiveScanCount != base {
			b.Fatalf("健康态全程扫描计数必须为 0，实测 %d", r.archiveScanCount-base)
		}
		if err := r.Close(); err != nil {
			b.Fatal(err)
		}
	})

	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("Backlog-N%d", n), func(b *testing.B) {
			dir := b.TempDir()
			cfg := Config{
				Pattern:  filepath.Join(dir, "app-%Y-%m-%d.log"),
				MaxSize:  int64(1) << 40,
				Compress: true,
				Now:      benchFixedNow,
			}
			// 预置 N 个未压缩积压归档（计时窗外，benchSeedArchives 既有口径：
			// mtime 相对真实时钟递减、匹配 D4 glob）。
			benchSeedArchives(b, dir, n)
			r := benchNew(b, cfg)
			// 预置失败账本（计时窗外）：N/10 条已放弃条目（键在扫描集合内，
			// 稳态保留并锻炼资格判定）+ 1 条陈旧条目（首 op 剪除，验证剪枝
			// 路径后进入零删除稳态）。
			ledger := make(map[archiveKey]int, n/10+1)
			for i := 0; i < n/10; i++ {
				name := fmt.Sprintf("app-2020-%d-%d.log", i/31+1, i%31+1)
				ledger[archiveKey{dir: dir, name: name}] = CompressMaxAttempts
			}
			ledger[archiveKey{dir: dir, name: "app-1999-1-1.log"}] = 1 // 陈旧待剪枝
			r.compressAttempts = ledger
			r.pendingHint.Store(true) // 积压态（门控开）
			// busy 预置：补压发起经 CAS skip 收敛（零突变可重复口径；
			// skip 路径仅 atomic 置位 + 静默 warning，无文件/goroutine 副作用）。
			r.compressBusy.Store(true)

			base := r.archiveScanCount
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.mu.Lock()
				r.maintainArchives()
				r.mu.Unlock()
				if r.archiveScanCount-base != i+1 {
					b.Fatalf("每 op 恰一次统一扫描（R2），期望 %d 实测 %d", i+1, r.archiveScanCount-base)
				}
			}
			b.StopTimer()
			r.compressBusy.Store(false)
			if err := r.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

// BenchmarkCompressBackpressure 度量补压入口与直压入口的同体量一致性
// （G5"补压路径 B/op 与直压一致（同体量同 allocs）"）：两侧均为完整
// compressAsync 生命周期（CAS → 定名 → goroutine gzip → 落盘 → Wait），
// 数据复用 BenchmarkCompressStream 口径（真实感日志文本 64KB/1MB 两档，
// b.SetBytes 报告 MB/s）。Direct = rotate 步骤 8 形态（路径直通）；
// Backlog = compressBacklog 选择发起形态（单元素快照 + O(N) min + path()
// 1 次 Join——发起机制的 O(1) 增量即两侧 allocs 差值上界，Unix 数值断言
// 归 T-M1-7/gate-5）。逐 op 拆卸（重建 src、删 .gz）入 StopTimer 窗，
// 稳态磁盘 ≤ 2×1MB×2 变体 <10MB。
func BenchmarkCompressBackpressure(b *testing.B) {
	benchSkipWindowsFS(b, "压缩成功路径依赖 Remove(src) 句柄语义（Windows 调研 G1 既有债），Unix 执行（05 §4 G6 表）")

	cases := []struct {
		name string
		size int
	}{
		{"64KB", 64 << 10},
		{"1MB", 1 << 20},
	}
	full := benchLogData(12000) // ≈1.2MB，与 BenchmarkCompressStream 同源
	for _, tc := range cases {
		if len(full) < tc.size {
			b.Fatalf("benchLogData 产出 %d < %d", len(full), tc.size)
		}
		data := full[:tc.size]

		b.Run(tc.name+"/Direct", func(b *testing.B) {
			dir := b.TempDir()
			src := filepath.Join(dir, "app.log")
			r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log")}}
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if err := os.WriteFile(src, data, filePerm); err != nil {
					b.Fatal(err)
				}
				if err := os.Remove(src + gzSuffix); err != nil && !os.IsNotExist(err) {
					b.Fatal(err)
				}
				b.StartTimer()
				r.compressAsync(src) // 直压入口（rotate 步骤 8 形态）
				r.compressWg.Wait()
			}
			b.StopTimer()
		})

		b.Run(tc.name+"/Backlog", func(b *testing.B) {
			dir := b.TempDir()
			src := filepath.Join(dir, "app.log")
			r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log")}}
			// 单元素扫描快照（计时窗外构造，逐 op 复用——compressBacklog
			// 只读不写快照）：模拟补压候选选择命中该归档。
			snapshot := []archiveFile{{
				dir:  dir,
				name: filepath.Base(src),
				mod:  benchFixedNow().Add(-time.Hour),
			}}
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if err := os.WriteFile(src, data, filePerm); err != nil {
					b.Fatal(err)
				}
				if err := os.Remove(src + gzSuffix); err != nil && !os.IsNotExist(err) {
					b.Fatal(err)
				}
				b.StartTimer()
				r.mu.Lock()
				r.compressBacklog(snapshot, false, nil) // 补压入口（选择+发起）
				r.mu.Unlock()
				r.compressWg.Wait()
			}
			b.StopTimer()
		})
	}
}
