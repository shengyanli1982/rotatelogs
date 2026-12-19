# rotatelogs 压缩可靠性与可观测性开发方案（C3 / C1 / C4）

> 版本: draft-2 | 日期: 2026-12-19 | 作者: Felix（Coding 子代理, 任务 #9）；draft-2 修订: 任务 #11
> 读者: 实现工程师 / 评审小组
> 性质: 纯开发方案文档。本方案不修改任何项目代码/脚本/配置/既有文档；全部实现动作均为"待执行任务"，按里程碑分批落地。
> **draft-2 修订依据**: 任务 #10 跨文档一致性审计与可评审级审查（对齐报告 A1–E2 / 审查笔记 F1–F6）+ Leader Q1–Q6 决议（2026-12-19，全部已批准）。上游规格/决策日志已升 draft-3（S15–S18）；本方案落点：阈值精确化（Q2/S17）、symlink 快照标志与候选排除（B1/S15）、gate 变体轮（Q3/Q4/S18）、编号消歧（A2）、里程碑准入准出对齐（C2）。
> 表达纪律: 规范性语句用"必须 / 禁止 / 可以（条件）"；文件/符号引用均为真实路径与符号名（经 Read/Grep 抽查核实）。

## 上游依据（引用关系）

| 上游文档 | 角色 | 本方案的消费方式 |
|---|---|---|
| [性能审计报告](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) | G1–G7 性能预算提案 + H1–H10 规格修订清单 | [01-performance-contract.md](01-performance-contract.md) 逐项承接 G 节数字；各分册按 H 清单落实；gate-5 提案承接 G7 |
| [技术规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) | 功能语义单一事实源（SSOT） | 分册实现步骤逐条映射规格章节；测试映射承接 §8.2/§8.3 |
| [决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) | D1–D5 权威定义 + S 级细化登记（S1–S18） | 本方案禁止重开 D1–D5；实现细化不得越出对应 D 边界 |
| [代码调研报告](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-codebase-research.md) | 功能矩阵 / CLI 全表 / 测试资产 / Windows 质量债（调研 G1/G2） | 实现落点与测试隔离策略的证据基线 |
| [产品验证报告](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-product-validation-research.md) | 优先级与用户签署范围协议（§6） | 里程碑排序 P0→P1→P2；C4 实验性承诺与止损条款 |
| [docs/DESIGN.md](../DESIGN.md) | 设计纪律、禁止项（§12.3）、章节结构 | 文档回写清单引用其章节号（见 [06-milestones-and-rollout.md](06-milestones-and-rollout.md)） |

> 注意：审计报告 **H 节不重开确认段（L261）**对 D 编号的复述存在笔误（如将 skip-if-busy 归于 D2——那是源码注释沿用的旧编号）。**D1–D5 的权威定义一律以决策日志 §1 为准**：D1=C3 默认修复、D2=C1 最新判定与无状态恢复、D3=清理交互、D4=C4 最小形态、D5=双平台验收策略。审计报告已在该段后追加勘误注（任务 #11，Leader Q6 批准，含 D1–D5 逐字引用与行号漂移注）。本方案全部引用按决策日志口径。

## 1. 目标与范围

| 优先级 | 功能 | 形态 | 决策锚点 | 里程碑 |
|---|---|---|---|---|
| P0 | C3 压缩积压补偿 | `--compress` 默认行为修复，无新旗标 | D1（用户确认的兼容性例外） | M1 |
| P1 | C1 延迟压缩 | `--compress-delay`，opt-in，默认 false | D2/D3 | M2 |
| P2 | C4 统计出口 | `--stats-file`，opt-in，默认空，实验性 | D4 + 用户签署保留 | M3 |

范围外（禁止纳入，规格 §2.2 反例清单全文承接）：zstd/xz/bzip2、磁盘缓冲/WAL、HTTP metrics/Web UI/SIGUSR1、Apache 完整兼容模式、Windows 既有质量债连带修复、copytruncate、日志解析/过滤/多路由、任何持久化状态文件、独立补压定时器/独立目录遍历。C2 钩子 / C5 权限留 backlog（语义空间预留见规格 §7.3）。

## 2. 决策与性能红线摘要（实现全程不得触碰）

**决策红线（D1–D5，禁止重开）**：
- D1：C3 默认修复、有界重试（上限 3）、verbose 可见、绝不阻塞数据通路。
- D2：最新归档 = ModTime 全序末元素（与 cleanup 同口径、同 DA-2 钳制）；无状态、重启自然恢复。
- D3：清理语义不变，到期即删无论压缩状态；在途 {src,gz} 精确排除 + 占 1 名额机制禁止改动。
- D4：C4 仅 `--stats-file` 事件驱动原子写（.tmp+Rename）固定 8 字段 JSON；失败单行 verbose；无信号/定时器/HTTP。
- D5：新功能单测 Windows+Unix 双平台必须绿、禁止 t.Skip；门禁/冒烟仍 Unix；既有 6 个 Windows 失败测试范围外留档。

**性能红线（用户核心要求：CPU 与内存双高，可测预算+基准+门禁固化，全文见 [01-performance-contract.md](01-performance-contract.md)）**：
- Write 热路径 allocs/op=0（跨平台硬断言）；ns/op 同机 A/B 中位回归 ≤5%。
- 固定缓冲：读 64KB / 写 64KB（2026-12-19 修订：读缓冲 4KB→64KB，依据见 [DESIGN.md](../DESIGN.md) §2.1 修订注）、rotate 经 `buf.Reset` 复用、pump OBS-N1 直读不变量，全部零改动。
- 健康态 rotate Δallocs/op=0、Δns/op ≤5ns（draft-2 Q2/S17 精确化）；"仅 --compress 无清理"健康态零新增扫描（pendingHint 门控，启动首扫除外）。
- C4 关闭态三零（0 分配 / 0 goroutine / 0 行为差异；"行为差异"=外部可观测行为，关闭态 mu 下计数累计不属行为差异，规格 §6.1/§6.6）；开启态锁内仅 ≤80B 值拷贝 ≤1µs（80B 按当前快照字段布局核算，新增字段须重新评审预算）、每事件 ≤25 allocs（v1 json.Marshal）、在途 goroutine ≤1、常驻 +0。
- gate-1 RSS≤16MB（全开态 + 全开态 -b 5 清理变体 + 仅压缩积压轮复测，Q4）、gate-2 零丢失（全开态 -s 100 对账轮 + -s 10 切分变体轮加测，Q3）不回归。
- 零新增常驻 goroutine/定时器/排队结构；常驻内存增量 <1KB 级 + 账本 O(失败数)。
- 新增 gate-5-performance 双层门禁：allocs 硬断言层（跨平台）+ ns 同机 A/B 相对阈值层（≤5%，-count≥5，A/A 噪声地板 <5%）。

**Leader 已批准的关键细化（必须纳入，详见分册）**：H1 pendingHint（atomic.Bool，三置位点=进程启动首扫/skip-if-busy 发生/压缩失败，扫描确认 pending=0 清零；扫描触发 refine 为 `(MaxBackups>0 ∨ MaxAge>0) ∨ (Compress ∧ pendingHint)`）；H2–H10 全部按审计报告落实（账本懒创建、排序复用边界、计数器 mu-int64 vs atomic 分工、go 语句移出临界区、v1 json.Marshal ≤25 allocs/事件、gate-5 双层门禁等）。登记见决策日志 §3 S10–S14。**draft-2 追加（Leader Q1–Q6 决议，登记 S15–S18 + Q5 定稿）**：S15 symlink 快照标志与补压候选排除（B1，T-C3-11）；S16 切分事件时序（锁内标记、Write 解锁后派发，晚于步骤 10 verbose）；S17 阈值精确化（≤5ns/≤25/≤8/≤1µs/≤80B）；S18 gate 变体轮（gate-1 -b 5 / gate-2 -s 10）；CompressMaxAttempts=3 与 M8/M9a/M9b 编号已定稿（调值须重新评审且禁止无界，verbose 格式中的 3 与常量绑定）。

## 3. 里程碑划分（准入/准出条件）

详细任务清单、验收命令与准出证据见 [06-milestones-and-rollout.md](06-milestones-and-rollout.md)。

| 里程碑 | 内容 | 准入条件 | 准出条件 |
|---|---|---|---|
| M1 = C3 | pendingHint + 统一扫描 refine + 账本 + 补压选择 + verbose 三格式 | 规格 draft-2（现 draft-3）评审通过；本方案分册评审通过 | T-C3 全族双平台绿（含审计新增双向扫描断言/三置位路径/账本上界/min 等价性 + draft-2 新增 T-C3-11 symlink 候选排除）；Compress=false 行为回归逐位一致；gate-1/2 基线轮不回归；BenchmarkRotateBackpressure 报告产出 |
| M2 = C1 | `--compress-delay` + M8 + 直压抑制 + 最新判定 + 重启恢复 | **M1 准出**（C1 的补压排除依赖 M1 的统一扫描与候选选择） | T-C1 全族 + T-INT-1 判定表 26 行双平台绿；C1 关闭态与 M1 行为逐位一致；C1 开启健康态 rotate Δallocs ≤0 基准佐证；gate-1/2 基线轮不回归（draft-2 C2 补齐，对齐 06 M2 准出） |
| M3 = C4 | `--stats-file` + M9a/M9b + 计数器 + 事件派发 + 原子写 + Close 等待 | M2 准出（事件派发点位于 M1/M2 定型的切分/压缩路径之后） | T-C4 全族双平台绿；三零断言（A17）过；BenchmarkWriteWithStats allocs=0 + A/B ≤5%；BenchmarkStatsSnapshot ≤25 allocs/事件 + 锁内段 ≤1µs 报告；-race 全量绿；goroutine 泄漏断言绿（draft-2 C2 补齐，对齐 06 M3 准出） |
| M4 = 门禁与文档回写 | gate-1/2 扩展轮 + gate-5-performance 新增 + DESIGN/README 回写 | M3 准出 | run-all.sh 全门禁 PASS（含 gate-5）；9 项冒烟不回归；双平台 CI 矩阵绿；文档回写清单逐项完成并有评审记录 |

任一里程碑中 gate-1/gate-2 回归且无法在变更集内修复：**必须整体回滚该变更集**（红线优先于功能价值，规格 §9.4）。

## 4. 文档索引

| 文档 | 内容 |
|---|---|
| [01-performance-contract.md](01-performance-contract.md) | 性能契约：G1–G5 预算数字表格化、测量纪律、逃逸验证方法、禁止项清单 |
| [02-c3-compress-backlog.md](02-c3-compress-backlog.md) | C3 实现分册：逐步骤落点（文件+符号+改动性质）、pendingHint、账本、补压选择、测试映射、实现顺序 |
| [03-c1-compress-delay.md](03-c1-compress-delay.md) | C1 实现分册：旗标/M8、直压抑制、最新判定、重启恢复、清理交互、与 C3 依赖 |
| [04-c4-stats-file.md](04-c4-stats-file.md) | C4 实现分册：旗标/M9a/M9b、计数器分工、事件派发、JSON v1、原子写、升级路径 |
| [05-testing-and-gates.md](05-testing-and-gates.md) | 测试与门禁：§8.2 20 条验收 + §8.3 测试矩阵承接与审计新增项、G6 基准族、gate-1/2 扩展、gate-5 双层设计、双平台 CI 矩阵 |
| [06-milestones-and-rollout.md](06-milestones-and-rollout.md) | 里程碑任务清单/验收命令/准出证据、文档回写清单、回滚预案、风险登记 |

## 5. 实现落点总览（文件级）

> 编号消歧（draft-2 A2）：本表列头 **M1–M4 为里程碑编号**（本文档 §3）；表内 **M8/M9a/M9b 为配置校验规则编号**（规格 §5.1/§6.1，落位 validate.go/New），两套编号命名空间不同，禁止混读。

| 文件 | M1 (C3) | M2 (C1) | M3 (C4) |
|---|---|---|---|
| `internal/rotator/constants.go` | 新增 `CompressMaxAttempts` | — | 新增 stats 版本常量 |
| `internal/rotator/config.go` | — | 新增 `CompressDelay` | 新增 `StatsFile` |
| `internal/rotator/validate.go` | — | 新增校验规则 M8 | 新增校验规则 M9b + `checkStatsFileDistinct`（校验规则 M9a，New 内调用） |
| `internal/rotator/rotator.go` | 新增 `pendingHint`/账本字段；修改 `New`/`rotate` 步骤 9 | 修改 `rotate` 步骤 8 | 新增计数器/`statsBusy`/`statsWg`；修改 `Write`/`rotate`/`Close` |
| `internal/rotator/cleanup.go` | 修改 `cleanup`/`evictExcess` 返回幸存者；提取比较器；`archiveFile` 增加 symlink 标志（`matchArchivesFlat` 既有判定处顺带记录，S15）；新增统一扫描收尾（剪枝+选择） | 最新判定消费同一排序 | — |
| `internal/rotator/compress.go` | 修改 `compressAsync`（skip/失败置位 + 账本记账） | — | 压缩完成事件派发 + 成功/失败计数 |
| `internal/rotator/stats.go`（新增文件） | — | — | 快照结构、序列化、原子写、派发 |
| `cmd/root.go` | — | 旗标注册/`buildConfig` | 旗标注册/`buildConfig` |
| `scripts/gates/` | — | — | gate-1/2 扩展 + gate-5 新增（M4） |

各步骤的符号级细节、改动性质与配套测试见对应分册。

（总览完）