# 05 测试与门禁：验收承接、基准族、gate 扩展与双平台 CI

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §8（H10 已并入 §8.4）；[性能审计](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) 预算 G6/G7；[代码调研](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-codebase-research.md) 调研 G1/G2（Windows 质量债）；[决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) D5、S14/S15/S17/S18；[性能契约](01-performance-contract.md)。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：B2（§5.3 删除 Healthy rotate 的 OR 相对回归分支，仅保留 Δns 绝对增量口径）；Q2/S17 阈值精确化（§4 表、§5.3）；Q3/S18（§5.2 新增 -s 10 切分变体轮）；Q4/S18（§5.1 -b 5 清理变体定稿）；B1/S15（§3.2 新增 T-C3-11）；A2（G 编号来源前缀消歧，见下注）。
> **G 编号命名空间注（draft-2 A2）**：本文"调研 G1/G2"指代码调研报告的缺口编号（Windows 句柄债/质量债）；"预算 G1–G7"（或"审计 Gn"）指性能审计报告 G 节预算编号。两套编号无对应关系，禁止裸写混用。
> 本文档是全部新增测试与门禁脚本的实施规格。测试函数名/脚本名为提案（评审可微调命名，断言语义不得变）。

## 1. 总则（承接规格 §8.1，强制）

1. 新功能单测必须在 Windows（windows/amd64）与 Unix（linux/amd64 或 darwin/arm64）双平台全部通过（D5）；**禁止 t.Skip**。
2. 禁止 Unix 权限/句柄语义假设（chmod 0500 模拟不可写、对 O_WRONLY 句柄 Truncate 等）；失败注入必须用既有包级注入点模式（`ioCopy`，`internal/rotator/compress.go`；C4 新增 `statsRename` 同款），真实文件系统 + 注入点，**禁止 mock 文件系统**（DESIGN §10.1/§12.3）。
3. 既有 6 个 Windows 失败测试范围外（D5，见 §7 隔离策略）；新测试必须独立于其通过状态。
4. 全仓测试保持零 `t.Parallel()`（包级注入点替换窗口依赖同包串行，`ioCopy` 注释既有纪律）。
5. 测量纪律全文见 [01-performance-contract.md](01-performance-contract.md) §3（allocs 可跨平台硬断言；ns 仅同机 A/B；-count≥5；A/A 噪声地板 <5%）。

## 2. 功能验收 20 条（规格 §8.2 全文承接）

| # | 验收项 | 表述 |
|---|---|---|
| A1 | C3 收敛 | 高频切分且压缩吞吐 ≥ 产出速率的测试中，输入结束后所有非延迟、非放弃归档必须为 `.gz`（覆盖率 100%，有界重试内） |
| A2 | 扫描复用 | 每次切分触发的目录扫描（readdir）次数必须 ≤1；Compress/清理全关时必须为 0 |
| A3 | 有界重试 | 持续失败注入下，同一归档压缩尝试必须恰为 3 次后放弃，且输出规格 §4.5 放弃警告行 |
| A4 | 账本剪枝 | 归档被删除/压缩成功后，其账本条目必须在下一轮扫描后消失 |
| A5 | 重启恢复 | 放弃后重启进程，该归档必须在后续切分中重新获得补压尝试 |
| A6 | Close 边界 | Close 禁止发起新补压；必须等待在途压缩；待补压归档在关停后保持未压缩 |
| A7 | C1 最新恒未压缩 | CompressDelay=true 连续 N 次切分中，任一时刻全序最新的未压缩归档必须未被压缩 |
| A8 | C1 次新终压缩 | 连续切分停止并等待在途完成后，次新及更旧归档必须全部为 `.gz`（无失败注入时） |
| A9 | tail 跨轮转 | 打开最新归档持续读取，跨越至少 2 次切分，必须能读到该归档全部字节（未被压缩删除） |
| A10 | tie-break 确定性 | 同 ModTime / DA-2 钳制场景下最新判定必须与 cleanup 全序末元素一致且可重复 |
| A11 | M8 | `--compress-delay` 无 `--compress` 必须 exit(1)、stderr 恰一行含前缀恰一次 |
| A12 | D3 清理优先 | 延迟中/待补压/已放弃归档命中清理必须被直接删除，禁止先压缩；在途文件必须被精确排除且占 1 名额 |
| A13 | 判定表全覆盖 | 规格 §3.2 表 A/B/C 每行必须有至少 1 个对应测试用例并通过 |
| A14 | C4 事件写 | 切分/压缩事件后 stats 文件必须存在且为合法 JSON，8 字段齐全、类型正确、version=1 |
| A15 | C4 原子性 | 并发读者在任意时刻读到的 stats 文件必须可完整解析（禁止半截 JSON） |
| A16 | C4 失败降级 | 写失败注入下主路径必须继续、退出码必须不变、verbose 必须恰一行规格 §6.5 格式警告 |
| A17 | C4 默认零成本 | `--stats-file` 为空时禁止产生任何文件/行为差异（与基线行为逐项一致） |
| A18 | M9a/M9b | stats 路径撞活跃/symlink/tmp 槽位或命中归档形状必须 exit(1) |
| A19 | C4 skip-if-busy | 慢写注入下事件必须跳过而非排队；Close 必须等待在途写且不改变退出码 |
| A20 | 计数器口径 | 重启后所有计数器必须归零；compress_pending 必须为最近扫描值（快照语义） |

## 3. 测试矩阵（规格 §8.3 承接 + 审计新增项）

### 3.1 规格既有测试族（提案函数名见各分册 §测试映射）

| 测试族 | 覆盖验收项 | 平台 | 分册 |
|---|---|---|---|
| T-C3-1 高频切分 .gz 覆盖率收敛 | A1 | Win+Unix | [02](02-c3-compress-backlog.md) |
| T-C3-2 扫描计数注入断言 | A2 | Win+Unix | 02 |
| T-C3-3 重试上限与放弃（警告格式钉住） | A3 | Win+Unix | 02 |
| T-C3-4 账本剪枝（白盒） | A4 | Win+Unix | 02 |
| T-C3-5 放弃后重启恢复 | A5 | Win+Unix | 02 |
| T-C3-6 Close 不发起新补压 | A6 | Win+Unix | 02 |
| T-C3-7 Compress=false 行为回归 | A17 同族 | Win+Unix | 02 |
| T-C1-1 最新恒未压缩 / T-C1-2 次新终压缩 | A7/A8 | Win+Unix | [03](03-c1-compress-delay.md) |
| T-C1-3 tail 跨轮转可读 | A9 | Win+Unix | 03 |
| T-C1-4 tie-break 与 DA-2 钳制一致性 | A10 | Win+Unix | 03 |
| T-C1-5 M8 校验 / T-C1-6 重启恢复 | A11 / 规格 §5.4 | Win+Unix | 03 |
| T-INT-1 判定表逐行用例（表 A4+B8+C14=26 行） | A12/A13 | Win+Unix | 03 |
| T-C4-1 事件写与字段正确性 / T-C4-2 原子性并发读 | A14/A15 | Win+Unix | [04](04-c4-stats-file.md) |
| T-C4-3 写失败注入（坏目录/tmp 被占/statsRename） | A16 | Win+Unix | 04 |
| T-C4-4 默认关闭零变化 | A17 | Win+Unix | 04 |
| T-C4-5 M9a/M9b 校验 | A18 | Win+Unix | 04 |
| T-C4-6 skip-if-busy 与 Close 等待 | A19 | Win+Unix | 04 |
| T-C4-7 计数器重启归零与 pending 快照语义 | A20 | Win+Unix | 04 |

### 3.2 审计新增项（H1–H10 配套，强制）

| 测试族（提案名） | 断言 | 依据 | 平台 |
|---|---|---|---|
| T-C3-8 `TestPendingHintScanGating` | **双向断言**：仅 --compress 无清理健康态（pendingHint 已清零、非首扫）扫描次数=0；注入 skip/失败造成积压后，下次切分必须触发扫描（≤1/切分）。启动首扫每进程 ≤1 单独断言 | H1/B 节（置位点遗漏是正确性风险） | Win+Unix |
| T-C3-9 `TestPendingHintSetPaths` | 三置位路径各一：skip-if-busy 发生 → pendingHint=true；压缩失败（含 openCompressPair 失败/panic 兜底）→ true；重启（New）→ true 且首次切分覆盖遗留归档。清零仅在扫描确认 pending=0 后 | H1（skip/失败/重启三路径钉住） | Win+Unix |
| T-C3-4 扩展（账本上界白盒） | 健康态 `compressAttempts==nil`；失败态条目数 ≤ 本轮扫描归档数；剪枝后不在扫描集合的键消失；**在途 src 条目豁免剪枝**（重试计数不复位） | H2/C 节 | Win+Unix |
| T-C3-10 `TestMinSelectionEquivalence` | MaxBackups=0 时 O(N) min 选择与 `sortByModTime` 全序首元素逐位等价（含同 ModTime/DA-2 钳制/name tie-break 场景，随机化数据集重复断言） | H3/C 节 | Win+Unix |
| T-C3-11 `TestBacklogSymlinkExclusion`（draft-2 B1/S15 新增） | 归档形状 symlink 不得成为补压候选：白盒构造 symlink=true 的 `archiveFile` 快照喂 `compressBacklog`，断言被排除且不计入 pending 误判——含"指向活跃文件"与"指向外部文件"两个子用例（白盒快照构造，无需真实 symlink/权限，双平台真绿禁 Skip）；既有清理测试（symlink 命中清理删链接本身）不回归；`matchArchivesFlat` 标志记录的真实文件系统正确性由既有 Unix 测试 `TestCleanupFlatSymlinkTargetMTime` 扩展断言钉住（仅加断言，不改既有语义） | 规格 §3.1 不变量 1 / §4.4（S15） | Win+Unix |
| T-C1-4 扩展（在途跳过） | 在途 src 恰为逻辑最新时，延迟豁免不误判"无候选"；两种实现口径在表 C 全行等价 | H5/D 节 | Win+Unix |
| T-C4-8 `TestStatsCriticalSectionAndCloseRace` | 临界区无逃逸（-gcflags=-m 结论复核+锁内段基准）；Close×并发 Write×压缩完成竞态压测无泄漏、无 .tmp 残留 | H7/E 节 | Win+Unix（-race 仅 Unix） |
| Close 竞态（T-C3-6/T-C4-6 内含） | Close 后零新 goroutine/零新补压/零新快照写；重复 Close 幂等 | S9/H8 | Win+Unix |

## 4. 新增基准族 G6（五项，审计预算 G6 逐项承接）

落位：`internal/rotator/bench_test.go` 追加（或新文件 `backlog_bench_test.go`/`stats_bench_test.go`，同包）；全部遵守既有纪律（`b.ResetTimer` 后计时、拆卸入 `b.StopTimer` 窗、固定时钟/预生成数据在计时窗外、`-benchmem` 必开、A/B 用 `runABAlternating` harness、增长型基准周期性 truncate 稳态 <10MB）。

| 基准 | 测量对象 | 口径与断言 | 平台 |
|---|---|---|---|
| `BenchmarkWriteWithStats` | C4 开启态 Write 热路径 | allocs/op=0、B/op=0 硬断言；ns/op 对 `BenchmarkWrite` 基线同进程 A/B 中位回归 ≤5% | allocs 层跨平台（Windows 受调研 G2 债限制时以 Flush 0-alloc 实证+代码检视佐证，见 §7）；ns 层 Unix |
| `BenchmarkRotateBackpressure/Healthy` | pendingHint 清零健康态 rotate | Δallocs=0；扫描计数=0 白盒断言 | Unix（文件系统依赖，Windows Skip 沿用 `BenchmarkRotate` 先例——基准 Skip 属调研 G2 既有债，非新测试反模式） |
| `BenchmarkRotateBackpressure/Backlog` | 预置 N 个未压缩归档+失败账本 | 补压选择+账本剪枝 allocs 上界（N=10/100/1000 档，对齐 Scan-N* 口径）；选择 Δallocs=0 | Unix |
| `BenchmarkStatsSnapshot/Disabled`、`/Enabled` | 事件点全路径（锁内拷贝+spawn+序列化+写 .tmp+Rename） | Disabled：0 allocs/0 goroutine；Enabled：≤25 allocs/事件（v1 Marshal）；锁内段单独计时（同机相对 ≤1µs）（draft-2 Q2/S17 精确化） | Disabled 跨平台；Enabled 文件系统轮 Unix |
| `BenchmarkCompressBackpressure` | 补压入口 vs 直压入口 | 同体量 B/op、allocs 一致（复用 `BenchmarkCompressStream` 口径，`b.SetBytes`） | Unix（Windows 调研 G1 句柄债） |

## 5. 门禁扩展与新增（Unix 执行，D5；M4 落地）

### 5.1 gate-1 扩展（`scripts/gates/gate-1-memory.sh`，修改）

- 既有基线轮**零改动保留**：1GB / `-s 10 -t 0` / ≥100 文件 / RSS≤16MB（darwin `/usr/bin/time -l` bytes、linux `-v` kbytes 双分支）。
- **新增三轮**（复用同一 RSS 提取与断言逻辑，建议提为脚本内函数；draft-2 Q4/S18 定稿）：
  1. 全开态轮：`-s 10 -t 0 --compress --compress-delay --stats-file "$T/stats.json"`；口径 1GB 不变、阈值 16MB 不变。
  2. 全开态 + 清理变体轮（Q4 已定稿，Leader 批准 2026-12-19）：在上轮基础上加 `-b 5`——覆盖清理+补压交互的最大内存场景（清理扫描/排序尾部+账本+stats 快照同时在场的峰值 RSS）；口径 1GB 不变、阈值 16MB 不变。
  3. 仅压缩积压轮（最大风险场景，审计 B 节）：`-s 10 -t 0 --compress`（无清理）——高频切分制造 skip 积压 + pendingHint 扫描 + .gz 无限累积；断言 RSS≤16MB 且退出码 0。
- 每轮独立 mktemp 子目录；`GATE1 PASS` 输出逐轮 RSS 与文件数。禁止缩水数据量（runbook focus_prompt 既有纪律）。

### 5.2 gate-2 扩展（`scripts/gates/gate-2-zero-loss.sh`，修改）

- 既有基线轮零改动保留：8M 行 FIFO / kill -TERM / 关 fd3 / wc+head+cmp+末字节四重校验 / 看门狗。
- **新增全开态两轮**（draft-2 Q3/S18 定稿，Leader 批准 2026-12-19）：
  1. 全开态单文件对账轮（保留）：同口径加 `--compress --compress-delay --stats-file "$T/stats.json"`；`-s 100` 保证单文件对账不变（压缩/延迟不触发——无切分则无压缩事件；stats 文件首事件前不存在属契约，轮末仅断言主数据零丢失，stats 存在性不作断言）。四重校验逐字复用。
  2. 全开态 **-s 10 切分变体轮**（Q3 新增）：同口径旗标、`-s 10` 高频切分——使压缩/延迟/切分事件路径在零丢失四重校验下被执行。对账细则：轮末 kill -TERM 后**等待进程退出**（在途压缩经 Close 的 compressWg.Wait 完成，禁止退出前抢读）；随后将全部 `.gz` 经 `gzip -dc` 解压、按切分序（归档名词典序即时间序，DA-2 场景下以 ModTime+name 全序为准）拼接，再接未压缩归档（延迟中最新一份）与活跃文件，得到重建流；对重建流执行与基线轮逐字相同的四重校验（行数 wc + 首行 head + cmp 逐字节 + 末字节）。stats 存在性同样不作断言。
- 结构风格保持：`set -euo pipefail`、`LC_ALL=C`、`GATE_DIR/REPO_ROOT` 推导、`ROTATELOGS_BIN` 覆盖否则强制重建、cleanup trap（kill 残留进程+关 fd+rm 临时目录）、`GATE2 PASS/FAIL` 单行结论。

### 5.3 gate-5-performance 新增（`scripts/gates/gate-5-performance.sh`，双层门禁，审计预算 G7/H10）

脚本结构必须对齐既有 gates 风格（bash、`set -euo pipefail`、`export LC_ALL=C`、`GATE_DIR="$(cd "$(dirname "$0")" && pwd)"`、`REPO_ROOT` 推导、mktemp+trap cleanup、`GATE5 PASS/FAIL` 结论行）；`run-all.sh` 按 `gate-*.sh` 通配自动纳入，无需改动 run-all（实现时核实通配序，gate-5 分钟级耗时排末位可接受）。

**第一层：allocs 硬断言层（跨平台语义，确定性指标）**

- 跑 `go test ./internal/rotator -bench 'BenchmarkWrite$|BenchmarkWriteWithStats|BenchmarkStatsSnapshot/Disabled' -benchmem -run '^$' -count=1`，解析输出断言：Write 族与 WriteWithStats 的 `allocs/op` 与 `B/op` 均为 0；StatsSnapshot/Disabled allocs=0。
- 白盒断言随单测执行（账本条目上界 T-C3-4、三零 T-C4-4、健康态免扫描 T-C3-8），gate-5 以 `go test -run 'TestPendingHint|TestAttemptLedger|TestStatsDisabled' -count=1` 显式再跑一轮并断言 PASS。
- 依据：allocs 由代码结构与逃逸分析决定，与 OS/CPU 无关（审计 §0.1 windows/darwin 逐位一致实证）。本层在 Windows runner 上执行不依赖文件系统的项（见 §8 CI 矩阵）；文件系统依赖项 Unix-only。

**第二层：ns 相对阈值层（仅同机 runner，文件系统轮 Unix-only）**

- 前置：先跑 A/A 校验（同配置双跑）确认噪声地板 <5%，否则本轮 FAIL（环境噪声超标，结论不可信）。
- A/B：基线（功能全关）vs 全开（C3+C1+C4），同进程紧邻交替，复用 `runABAlternating` harness（`internal/rotator/bench_test.go`；禁止用框架 -count 序输出冒充交错配对——其实为 Old×N→New×N 连续段）。`-count=5` 起，取中位数+区间。
- 断言：Write ns/op 中位回归 ≤5%；Healthy rotate Δns ≤5ns（同机 A/B；draft-2 B2 删除 OR 相对回归分支 + Q2/S17 精确化）；StatsSnapshot/Enabled ≤25 allocs/事件（allocs 复核）+ 锁内段同机相对 ≤1µs。
- 禁止：绝对 ns 阈值跨平台断言（P9）；跨 runner 对比结论。
- 输出：逐基准 Old/New 中位数、回归百分比、A/A 噪声地板值，全部写入 PASS 行附注（准出证据）。

### 5.4 既有家门不回归（规格 §8.4）

| 门禁 | 要求 |
|---|---|
| gate-3 交叉构建 | CGO_ENABLED=0 三平台继续通过；go.mod/go.sum 零变更 |
| gate-4 覆盖率 | 继续 >80%（-race，Unix）；新增代码（stats.go/backlog 逻辑/M8/M9）必须纳入覆盖 |
| 既有 9 项冒烟 | 全部继续通过（Unix）；禁止修改既有冒烟脚本断言语义 |

## 6. 双平台 CI 矩阵

| 项 | Windows (amd64) | Unix (linux/amd64 或 darwin/arm64) |
|---|---|---|
| 新功能单测（T-C3/T-C1/T-INT/T-C4 全族） | 必须绿（禁 t.Skip；§7 隔离既有 6 失败） | 必须绿 |
| 既有单测 | 6 失败测试隔离后必须绿 | 必须绿 |
| -race | 不要求（Windows 工具链约束按现状） | **必须**：`go test ./... -race -count=1`（gate-4 同口径） |
| allocs 硬断言（gate-5 第一层非文件系统项） | 执行（WriteWithStats 若受调研 G2 限制则按 §7 降级口径记录） | 执行 |
| 文件系统依赖基准/白盒扫描计数 | 不执行（调研 G2 债） | 执行 |
| gate-5 第二层（ns A/B） | 禁止（ns 禁外推+基准不可跑） | 执行（同机 runner） |
| gate-1/2/3/4、9 项冒烟 | 不执行（D5：门禁仍 Unix） | 执行 |
| 交叉构建产物验证 | 产物在 Windows 冒烟（手动/后续项） | gate-3 构建 |

## 7. Windows 既有 6 失败测试隔离策略（D5，范围外债务不修复）

- 名单（代码调研 G1 实测，禁止扩大或缩小）：`TestExecuteFileCreationFailureExitsStartup`（0o500 权限位不阻止创建）+ 压缩族 5 个：`TestCompressAsyncNormal`、`TestCloseWaitsCompression`、`TestCompressDoesNotOverwriteExistingGz`、`TestRotateTriggersCleanupCompress`、`TestCleanupMaxBackupsBoundWithCompress12Rounds`（源文件删除/句柄语义差异）。
- 隔离方式：**调用层过滤，禁止改测试文件**（不得加 t.Skip/改断言——那是 D5 反模式）。Windows 全量命令用 Go 官方 `-skip` 旗标：

```powershell
go test ./... -count=1 -skip "TestExecuteFileCreationFailureExitsStartup|TestCompressAsyncNormal|TestCloseWaitsCompression|TestCompressDoesNotOverwriteExistingGz|TestRotateTriggersCleanupCompress|TestCleanupMaxBackupsBoundWithCompress12Rounds"
```

- 口径说明：`-skip` 是运行器选择器，非测试代码内 Skip；6 测试在 Unix 全量中照常执行且必须绿。CI 的 Windows job 必须在日志中显式打印隔离名单（可追溯，防静默扩大）。
- 新功能测试若与这 6 个测试共享助手/夹具，必须保证在隔离态下独立可跑（不依赖其先行执行）。
- Windows 基准降级口径（审计 §0.1 先例）：`BenchmarkWrite`/`BenchmarkRotate` 等依赖 `benchTruncateActive`（O_WRONLY Truncate）不可跑；Write 0-alloc 的 Windows 佐证 = `BenchmarkFlush`/`BenchmarkIdleFlush` 0-alloc 实证 + 代码检视 + Unix 硬断言，结论标注推断级别，禁止伪造实测。

## 8. 验收命令汇总（各里程碑准出引用）

```bash
# Unix 全量（每里程碑准出必跑）
go test ./... -count=1
go test ./... -race -count=1
# 基准（Unix，-count≥5，A/A 先行）
go test ./internal/rotator -bench 'BenchmarkRotateBackpressure|BenchmarkStatsSnapshot|BenchmarkWriteWithStats|BenchmarkCompressBackpressure' -benchmem -run '^$' -count=5
# 门禁（Unix，M4 后含 gate-5）
bash scripts/gates/run-all.sh
```

```powershell
# Windows 全量（隔离口径，每里程碑准出必跑）
go test ./... -count=1 -skip "TestExecuteFileCreationFailureExitsStartup|TestCompressAsyncNormal|TestCloseWaitsCompression|TestCompressDoesNotOverwriteExistingGz|TestRotateTriggersCleanupCompress|TestCleanupMaxBackupsBoundWithCompress12Rounds"
```

（测试与门禁分册完）