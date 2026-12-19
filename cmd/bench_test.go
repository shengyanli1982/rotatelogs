package cmd

// bench_test.go —— pump 主循环端到端基准（性能工程阶段 1，2026-11-13）。
//
// 口径：聚合吞吐（b.SetBytes=每 op 泵送字节数 → 报告 MB/s）。链路为
// bytes.Reader（模拟已就绪的 stdin，无 pipe syscall 阻塞）→ bufio.Reader
// 4KB 块读 → Rotator.Write（生产守卫形态）→ bufio 64KB → 文件。
//
// 测量纪律：
//   - 逐轮在 StopTimer 内全量重建状态（Close + 清目录 + New + 新 Reader），
//     保证每 op 的归档/uniqueName 探测状态恒定；拆卸不计时（规则 3/8）。
//   - NoRotate-ProdBaseline 用生产默认形态：RotationTime=24h + 真实时钟
//     （Now=nil）+ MaxSize=100MB → 每 4KB Write 触发一次 time.Now 守卫。
//   - Rotate256KB 为放大形态（每 op 触发 4 次 rotate）：CLI --max-size
//     最小 1MB，本变体用于让 rotate 成本在端到端吞吐中可见，生产口径
//     换算时按数据量/MaxSize 比例折算。
//   - ns/op 仅作参考（darwin+APFS 文件系统密集路径跨进程漂移 ~38%）；
//     allocs/op 与 B/op 为确定性指标。darwin 平台标注：含 open/close
//     syscall，禁止外推 Linux。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shengyanli1982/rotatelogs/internal/rotator"
)

// benchPumpSize 是每 op 泵送的数据量（1MB ≈ 8700 行真实感日志）。
const benchPumpSize = 1 << 20

// benchPumpData 生成确定性伪随机真实感日志文本（与 internal/rotator 基准
// 同构；跨包无法复用测试 helper，逻辑就地复制并固定同一 PCG 种子）。
func benchPumpData(size int) []byte {
	rng := rand.New(rand.NewPCG(42, 7))
	levels := [4]string{"INFO", "WARN", "ERROR", "DEBUG"}
	urls := [4]string{"/api/v1/items", "/api/v1/orders", "/healthz", "/api/v2/search"}
	var sb strings.Builder
	sb.Grow(size + 256)
	for i := 0; sb.Len() < size; i++ {
		fmt.Fprintf(&sb, "2026-11-13T%02d:%02d:%02d.%03dZ %s [svc.handler] request completed id=%06d dur_ms=%d path=%s\n",
			rng.IntN(24), rng.IntN(60), rng.IntN(60), rng.IntN(1000),
			levels[rng.IntN(4)], i, rng.IntN(500), urls[rng.IntN(4)])
	}
	return []byte(sb.String()[:size])
}

// BenchmarkPump 度量 stdin→Rotator 端到端泵送吞吐。
func BenchmarkPump(b *testing.B) {
	data := benchPumpData(benchPumpSize)
	cases := []struct {
		name       string
		pattern    string
		maxSize    int64
		rotTime    time.Duration
		now        func() time.Time
		symlinkOff bool
	}{
		{"NoRotate-ProdBaseline", "app-%Y-%m-%d.log", 100 << 20, 24 * time.Hour, nil, true},
		{"Rotate256KB", "app.log", 256 << 10, 0, nil, true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			cfg := rotator.Config{
				Pattern:      filepath.Join(dir, tc.pattern),
				MaxSize:      tc.maxSize,
				RotationTime: tc.rotTime,
				Now:          tc.now,
			}
			var r *rotator.Rotator
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if r != nil {
					if err := r.Close(); err != nil {
						b.Fatal(err)
					}
				}
				if err := os.RemoveAll(dir); err != nil {
					b.Fatal(err)
				}
				if err := os.Mkdir(dir, 0o755); err != nil {
					b.Fatal(err)
				}
				var err error
				if r, err = rotator.New(cfg); err != nil {
					b.Fatal(err)
				}
				reader := bytes.NewReader(data)
				b.StartTimer()
				if err := pump(context.Background(), reader, r); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if r != nil {
				if err := r.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// ============================================================================
// 真管道 A/B 基准（2026-12-19，pump 读缓冲 4KB→64KB 优化的实证度量）
//
// 缺口：上方 BenchmarkPump 以 bytes.Reader 模拟 stdin——内存内拷贝、零读
// syscall，无法观测读缓冲尺寸在生产管道场景（stdin 为 os.Pipe）的真实
// 影响；pprof 证据显示 Windows 端到端 CPU 剖析的 runtime.cgocall（syscall）
// 占 74.0% flat，读侧每 4KB 一次 Read syscall 是写侧 bufio 64KB 摊销后的
// 最大剩余 syscall 项。
//
// 口径：os.Pipe 构造 producer-consumer。producer goroutine 以 1MB 固定块
// 持续写入 write 端共 pipeABTotal 字节后关闭（Close = EOF 信号）；consumer
// 走 pumpBuffered 真读循环。A=4KB（旧默认）、B=64KB（新默认），紧邻轮级
// 交替采样（old→new→old→new…），唯一变量为读缓冲尺寸。
//
// consumer 写端为 io.Discard：将 A/B 差异聚焦在管道读 syscall 次数
// （8MB 下 4KB 侧 2048 次 Read vs 64KB 侧 128 次），排除文件系统噪声
// （darwin+APFS 跨进程漂移 ~38% 已知）；含 Rotator 的端到端口径由上方
// BenchmarkPump 覆盖，但其 stdin 源无读 syscall、不反映本变量。
//
// 测量纪律：与 internal/rotator 的 runABAlternating/reportAB 同构（跨包
// 无法复用测试 helper，就地精简）——逐 op 手动计时、每 op 全量重建管道
// 状态、每侧奇数样本保证中位数取真实样本、测量期关闭 GC 消除分配侧
// 触发的 GC assist 落入对侧计时窗的交叉污染。ns/op 与 MB/s 仅同机同
// 进程紧邻交替可比；两侧 allocs/op 恒等（同一代码路径，仅 buf 字节数
// 不同，B/op 差恰为两 size 之差 +60KB），无 alloc 回归面。
// ============================================================================

const (
	// pipeABTotal 是 A/B 单 op 泵送总量：8MB 使两侧 Read syscall 次数差
	// （2048-128 次）显著大于单次调度噪声。
	pipeABTotal = 8 << 20
	// pipeABBlock 是 producer 单次写入的固定块大小（1MB）。
	pipeABBlock = 1 << 20
	// pipeABSamples 是每侧采样数（奇数保证中位数取真实样本；internal/
	// rotator abSamples=101 的精简规模，兼顾统计稳健与运行时长）。
	pipeABSamples = 41
)

// pumpPipeOnce 执行一次真管道泵送并返回耗时 ns：producer goroutine 以
// 1MB 固定块将 pipeABTotal 字节写入管道后关闭写端（EOF）；consumer 以
// size 读缓冲走 pumpBuffered 读循环（写端 io.Discard）。block 由调用方
// 一次性生成复用（数据内容不影响管道字节透传，且避免每 op 重复生成
// 引入非计时噪声）。
func pumpPipeOnce(b *testing.B, size int, block []byte) float64 {
	b.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		b.Fatal(err)
	}
	// consumer 异常提前返回时解除 producer 写阻塞，防 goroutine 泄漏。
	defer pr.Close()
	errCh := make(chan error, 1)
	go func() {
		var err error
		for written := 0; written < pipeABTotal; written += len(block) {
			if _, werr := pw.Write(block); werr != nil {
				err = werr
				break
			}
		}
		if cerr := pw.Close(); err == nil {
			err = cerr
		}
		errCh <- err
	}()
	t0 := time.Now()
	perr := pumpBuffered(context.Background(), pr, io.Discard, size)
	elapsed := float64(time.Since(t0).Nanoseconds())
	if perr != nil {
		b.Fatal(perr)
	}
	if werr := <-errCh; werr != nil {
		b.Fatal(werr)
	}
	return elapsed
}

// pipeABMedian 返回样本中位数（先排序，副作用由调用方接受；min/max 取
// 排序后端点）。
func pipeABMedian(xs []float64) float64 {
	slices.Sort(xs)
	return xs[len(xs)/2]
}

// reportPipeAB 输出 A/B 汇总：两侧 ns 中位、吞吐 MB/s（pipeABTotal /
// ns 中位）与 Δ%（负=64KB 侧更快），经 b.Logf 与 ReportMetric 双通道
// 输出（先例口径：框架 run 校准重复执行函数体，ReportMetric 以最后
// 一次为准）。
func reportPipeAB(b *testing.B, oldNs, newNs []float64) {
	b.Helper()
	oldMed, newMed := pipeABMedian(oldNs), pipeABMedian(newNs)
	mbs := func(ns float64) float64 { return float64(pipeABTotal) / (ns / 1e9) / bytesPerMB }
	oldMBs, newMBs := mbs(oldMed), mbs(newMed)
	delta := (newMed - oldMed) / oldMed * 100
	b.ReportMetric(oldMed, "old-ns/op")
	b.ReportMetric(newMed, "new-ns/op")
	b.ReportMetric(oldMBs, "old-MB/s")
	b.ReportMetric(newMBs, "new-MB/s")
	b.ReportMetric(delta, "Δ%")
	b.Logf("PumpPipeAB(8MB/op): 4KB med=%.3fms (%.0f MB/s) [%.3f, %.3f] | 64KB med=%.3fms (%.0f MB/s) [%.3f, %.3f] | Δ=%+.1f%%",
		oldMed/1e6, oldMBs, oldNs[0]/1e6, oldNs[len(oldNs)-1]/1e6,
		newMed/1e6, newMBs, newNs[0]/1e6, newNs[len(newNs)-1]/1e6, delta)
}

// BenchmarkPumpPipeAB 真管道 A/B：4KB（旧默认）vs 64KB（新默认）读缓冲
// 的 pump 端到端吞吐实证（读 syscall 次数 ÷16 的收益对账）。
func BenchmarkPumpPipeAB(b *testing.B) {
	block := benchPumpData(pipeABBlock)
	oldNs := make([]float64, 0, pipeABSamples)
	newNs := make([]float64, 0, pipeABSamples)
	gcRestore := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(gcRestore)
	for i := 0; i < pipeABSamples; i++ {
		oldNs = append(oldNs, pumpPipeOnce(b, 4<<10, block)) // old 先行：紧邻交替
		newNs = append(newNs, pumpPipeOnce(b, 64<<10, block))
	}
	reportPipeAB(b, oldNs, newNs)
}
