# 01 性能契约：CPU 与内存双高要求（规范性）

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [性能审计报告](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) G1–G7（数字逐项承接，禁止放宽）；[规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §7.1；用户核心要求（CPU 执行效率与内存使用效率必须同时达到高要求，以可测预算+基准+门禁显式固化）。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：规范性阈值精确化（Q2/S17：≤5ns/≤25/≤8/≤1µs/≤80B，收紧方向合法；审计 G 节原文不动，收紧经审计勘误注登记）；证据性估计标注 [估计]（D3 建议）；调研缺口编号加"调研"前缀（A2）；gate-1 -b 5 变体（Q4/S18）。
> 地位: 本文档是 C3/C1/C4 全部实现的性能验收单一口径。任何实现 PR 必须以本文档预算为验收断言；预算收紧可以、放宽禁止（放宽须回到用户重新签署）。
> 编号命名空间（draft-2 A2）：本文档 G1–G7 为审计报告预算/门禁编号；codebase-research 缺口编号带"调研"前缀（调研 G1/G2）。
> 修订登记（2026-12-19，读缓冲 4KB→64KB）：§1 条款 1 与 §2 G5"固定缓冲"行的"读 4KB"同步为"读 64KB"，硬红线语义不变（固定缓冲红线本身不动，仅数值更新）。依据：pprof 剖面 + 真管道 A/B 基准实测，详见 [DESIGN.md](../DESIGN.md) §2.1 修订注。

## 1. 总则

1. 新功能**禁止**放弃既有高性能设计：Write 热路径 0-alloc、固定缓冲（读 64KB / 写 64KB）、`buf.Reset` 复用、gate-1 RSS≤16MB、gate-2 零丢失、零新增常驻 goroutine/定时器，全部为硬红线。
2. 每项预算必须可测：allocs/op、B/op、ns/op（同机相对）、扫描次数、goroutine 数、账本条目数均为可断言指标；对应基准族与门禁见 [05-testing-and-gates.md](05-testing-and-gates.md)。
3. 功能价值**禁止**作为放宽性能契约的理由（长期记忆 dd7d5101 同向）。

## 2. 预算数字总表（G1–G5，逐项承接审计 G 节）

### G1 Write 热路径

| 指标 | 预算 | 断言方式 | 平台 |
|---|---|---|---|
| allocs/op | **=0**（硬断言） | 既有 `BenchmarkWrite` 四子基准口径（`internal/rotator/bench_test.go`）；C4 开启态加测一轮 `BenchmarkWriteWithStats` | 跨平台有效（allocs 由代码结构与逃逸分析决定；审计 §0.1 实证 windows 与 darwin allocs 逐位一致） |
| B/op | =0 | 同上，与 allocs 同步断言 | 跨平台 |
| ns/op | 中位数回归 **≤5%**（基线 vs C3+C1+C4 全开） | 同机同 runner 同进程紧邻交替 A/B，-count≥5 取中位+区间；≤5% 与 A/A 噪声地板一致，低于此无法与噪声区分 | 仅同机相对；Windows 本机 `BenchmarkWrite` 不可跑（调研 G2 债），Unix 执行 |
| bytes_written 累计成本 | mu 下普通 int64 加法，预期 Δns ~1–2ns [估计]（占 Write 基线数百 ns 级 <1%；证据性估计，非规范阈值） | 代码检视 + A/B 中位 | — |

禁止项：Write 内**禁止**新增任何 atomic RMW、系统调用、分配、字符串操作。`compress_success`/`compress_failed` 的 atomic 累计只发生在异步压缩 goroutine（锁外），**禁止**进入 Write。

> 口径说明：G1 的"Write 内"指每次 Write 必经的非切分路径。rotate 分支内既有 atomic CAS 先例（`RotateFlag.CompareAndSwap`、`compressBusy.CompareAndSwap`，见 `internal/rotator/rotator.go` rotate 与 `internal/rotator/compress.go` compressAsync）不受此限；新增 `pendingHint.Load`（非 RMW）与 `statsBusy` CAS（仅 --stats-file 启用且事件发生时）均位于低频 rotate/事件分支，计入 G2/G4 预算。

### G2 rotate 路径

| 场景 | 指标 | 预算 | 断言方式 |
|---|---|---|---|
| 健康态（无跳过无失败，pendingHint 已清零、非首扫） | Δallocs/op | **=0** | `BenchmarkRotateBackpressure/Healthy`（Unix）+ 白盒 |
| 健康态 | Δns/op | **≤5ns**（一次 atomic.Bool.Load + 分支；draft-2 Q2/S17 精确化） | 同机 A/B（`runABAlternating` harness） |
| 仅 Compress 无清理、健康态 | 扫描次数 | **=0**（启动首扫除外） | 白盒扫描计数注入断言（T-C3-2 同族，双向：健康态=0 / 积压态触发） |
| 启动首扫 | 次数 | 每进程 **≤1**（Compress=true 时）；成本=一次既有口径统一扫描（readdir + 3 alloc/文件 + 原地排序） | 白盒计数 |
| 积压态 | readdir | **≤1/切分**（R2 不变） | 扫描计数注入 |
| 积压态 | 补压候选选择 Δallocs | **=0**（复用已排序切片或 O(N) min，禁止排序副本） | `BenchmarkRotateBackpressure/Backlog`（N=10/100/1000 档） |
| 账本 | 健康态 allocs | **=0**（懒创建，nil 直至首次失败） | 白盒（nil 断言）+ 基准 |
| 账本 | 失败态 allocs | **≤ 失败归档数 × (1 路径 Join + map 桶摊销)**；回退路径零 Join | 白盒 + 基准 |
| 账本 | 条目上界 | **= 本轮扫描归档数**（剪枝保证） | 白盒断言（T-C3-4） |
| 补压启动 | 每切分 | **≤1**（S4 FIFO） | 白盒 |
| C1 开启健康态 | Δallocs | **≤0**（直压移除为负成本） | `BenchmarkRotate` C1 on/off A/B（Unix） |

### G3 C4 关闭态（三零断言，跨平台硬断言）

| 指标 | 预算 | 断言方式 |
|---|---|---|
| allocs | **=0**（事件点单分支短路） | `BenchmarkStatsSnapshot/Disabled` + A17/T-C4-4 |
| goroutine Δ | **=0** | goroutine 计数断言 |
| 行为差异 | **=0**（stdout/stderr/归档产物逐字节一致） | A17/T-C4-4 基线对照 |

### G4 C4 开启态

| 指标 | 预算 | 断言方式 |
|---|---|---|
| 锁内临界区 | 仅 **≤80B 值拷贝**（按当前快照字段布局：5×int64+string 头+time.Time 核算；新增字段须重新评审预算）、**0 锁内堆分配**、时长上界 **≤1µs**（同机相对口径：持锁段 A/B 回归 ≤5% 亦可；draft-2 Q2/S17 精确化） | `-gcflags=-m` 逃逸实证 + 临界区基准（`BenchmarkStatsSnapshot/Enabled` 锁内段单独计时） |
| 每快照事件总 allocs | **≤25**（v1 json.Marshal 方案）或 **≤8**（手写 append 方案，含 spawn 2–3；draft-2 Q2/S17 精确化） | `BenchmarkStatsSnapshot/Enabled -benchmem`（Unix） |
| spawn 与序列化位置 | 全部锁外 | 代码检视 + 逃逸实证 |
| goroutine | 在途 **≤1**（statsBusy CAS）、常驻 **+0** | -race + goroutine 计数断言 |
| Close | 经 statsWg 等待，无泄漏 | T-C4-6 + 泄漏断言 |
| skip-if-busy | **无排队结构**（无 channel/队列字段），高频事件丢弃不堆积；内存上界=1 份在途快照+1 个 .tmp 文件 | 代码检视（结构体字段审计）+ T-C4-6 |

### G5 内存与 goroutine 总账

| 项 | 预算 |
|---|---|
| gate-1 RSS | **≤16MB**：全开态（C3+C1+C4+Compress+清理）复测，1GB / -s 10 / -t 0 / ≥100 文件口径不变；全开态另加 **-b 5 清理变体**（清理+补压交互最大内存场景，Q4/S18）；另加"仅 --compress 无清理 + skip 积压"轮（最大风险场景） |
| 新增常驻内存 | 账本上界=扫描归档数×(~路径串+int)（失败态才有）；pendingHint 1×atomic.Bool；计数器 ~5×int64+2×atomic.Int64（实现落位为 3×mu-int64 + 2×atomic.Int64，在此上界内）；statsBusy 1×atomic.Bool——**合计 <1KB 级 + 账本 O(失败数)** |
| 常驻 goroutine/定时器 | **+0**。新增瞬态 goroutine 两类（压缩既有、stats 每事件）各 ≤1 在途，生命周期=单次任务 |
| 固定缓冲 | 读 64KB / 写 64KB、`buf.Reset` 复用（性能工程 C3）、pump OBS-N1 直读不变量**全部保持，零改动** |
| 压缩瞬态 | 补压路径 B/op 与直压一致（同体量同 allocs）；任一时刻 ≤1 套瞬态压缩缓冲（32KB io.Copy scratch + flate 态）；压缩在途时常驻增量=0 |

## 3. 测量纪律（承接 `internal/rotator/bench_test.go` L3-34 与 `cmd/bench_test.go` L9-19 注释，强制）

1. **allocs/op、B/op 为确定性硬指标**，可跨平台断言（审计本机实证：FormatName allocs 0/4/5 与 darwin 报告逐位一致）。
2. **ns/op 禁止跨平台外推绝对阈值**：依赖 syscall/文件系统/CPU 微架构/计时器（darwin+APFS 跨进程漂移 ~38%，open+close ≈ 30–60×stat）。只允许同机同 runner **同进程紧邻交替 A/B** 相对比较。
3. A/B 规程：-count≥5 取中位数+区间；先跑 **A/A 校验确认噪声地板 <5%**（`bench_test.go` A/A 注释，L721-722）；复用既有 `runABAlternating` harness（`internal/rotator/bench_test.go`）。注意框架 -count 序输出为 Old×N 连续段→New×N 连续段（非交错），同进程紧邻配对必须走手动 harness。
4. setup 后一律 `b.ResetTimer()`；逐轮拆卸落在 `b.StopTimer()` 窗口内；固定时钟/预生成数据置于计时窗外；`-benchmem` 必开。
5. 文件系统依赖基准 Windows 上 Skip（既有 `BenchmarkRotate` 先例，属调研 G2 已知债、非新测试反模式）；**新功能单元测试禁止 t.Skip**（D5）。
6. 磁盘写满防护：增长型基准周期性 truncate/重建，稳态磁盘占用 <10MB（既有规则 9）。

## 4. 逃逸验证方法（强制，每个涉及计数器/快照/闭包的 PR）

1. `go build -gcflags='-m' ./internal/rotator`：确认计数器递增不逃逸（输出 "does not escape"）；确认锁内快照构造无 heap 分配语句。
2. 计数器必须为 Rotator 结构体**值字段**（int64 / atomic.Int64），禁止指针、禁止接口实参（接口方法实参无条件 heap 逃逸——serena global/go-perf/alloc-escape-verification 纪律）。
3. go 语句（闭包/快照逃逸 ~1–2 allocs）必须位于 mu 解锁之后（见 [04-c4-stats-file.md](04-c4-stats-file.md) 派发设计）；以 `-gcflags=-m` 输出佐证逃逸点归属锁外语句。
4. Unix 基准 `-benchmem` 复核 allocs/op 与逃逸结论一致；结论禁止凭直觉（记忆纪律）。

## 5. 禁止项清单（汇总，实现评审逐条对照）

| # | 禁止项 | 依据 |
|---|---|---|
| P1 | Write（非切分路径）内新增 atomic RMW / syscall / 堆分配 / 字符串操作 | G1 |
| P2 | 补压选择新建排序副本切片；为"最新判定"单独再排序 | G2 / 审计 C、D 节 |
| P3 | 账本 eagerly make（健康态必须 nil） | G2 / H2 |
| P4 | 新增常驻 goroutine / 定时器 / channel 排队结构（压缩与 stats 均为事件驱动瞬态 spawn + CAS skip-if-busy） | G4/G5 / DESIGN §4.3、§12.3 |
| P5 | mu 锁内 JSON 序列化 / 文件 IO / go 语句（闭包逃逸） | G4 / 规格 §6.4 |
| P6 | 改动 pump / Write 缓冲尺寸 / OBS-N1 / `buf.Reset` 复用 | G5 / 规格 §7.1 ③ |
| P7 | 为补压新增独立目录遍历（每切分 readdir ≤1） | R2 / G2 |
| P8 | 跨压缩常驻复用 flate 状态或 32KB scratch（瞬态换零常驻是既有正确取舍；未来优化须实测收益后另行决策） | 审计 F 节 |
| P9 | ns/op 绝对阈值跨平台断言 | 测量纪律 2 |
| P10 | 账本/延迟标记/统计累计持久化到磁盘 | Stateless per-invocation（DESIGN §1.5）/ D2 |

## 6. 预算与验证载体对照

| 预算 | 基准/测试载体（详见 [05-testing-and-gates.md](05-testing-and-gates.md)） | 门禁 |
|---|---|---|
| G1 | `BenchmarkWrite`（既有）+ `BenchmarkWriteWithStats`（新增） | gate-5 硬断言层（全平台）+ 相对阈值层（Unix） |
| G2 | `BenchmarkRotateBackpressure/Healthy`、`/Backlog`（新增）+ T-C3-2/4/8/9/10 白盒 | gate-5 文件系统轮（Unix-only） |
| G3 | `BenchmarkStatsSnapshot/Disabled` + T-C4-4 | gate-5 硬断言层（全平台） |
| G4 | `BenchmarkStatsSnapshot/Enabled` + T-C4-6/8 + -race | gate-5（Unix） |
| G5 | gate-1 扩展轮 + `BenchmarkCompressBackpressure` | gate-1（16MB 阈值不变） |

（性能契约完）