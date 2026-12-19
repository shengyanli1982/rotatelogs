# 06 里程碑与发布：任务清单、准出证据、文档回写、回滚与风险

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §8.4/§9；[产品验证](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-product-validation-research.md) §6（用户签署）；[决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) D1–D5、S15/S17/S18；[docs/DESIGN.md](../DESIGN.md)（回写目标章节）。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：C2（§1 M1 准入补规格评审通过）；B1/S15（M1 任务 3/4 补 symlink 快照标志与 T-C3-11）；Q2/S17（M3 准出阈值精确化）；Q3/Q4/S18（M4 任务 1 与准出 gate 变体轮同步）。
> 本方案为纯文档，以下全部实现/回写动作均为**待执行任务**，按里程碑分批落地；本文档不执行任何代码或既有文档修改。

## 1. 里程碑总表

依赖链：M1 → M2 → M3 → M4（严格串行准出；每里程碑准入 = 上一里程碑准出 + 对应分册评审通过）。M1 准入 = **规格 draft-2（现 draft-3）评审通过** + 本方案分册评审通过（README §3；draft-2 C2 补齐）。

| 里程碑 | 交付 | 分册 |
|---|---|---|
| M1 | C3 压缩积压补偿（默认修复） | [02-c3-compress-backlog.md](02-c3-compress-backlog.md) |
| M2 | C1 --compress-delay | [03-c1-compress-delay.md](03-c1-compress-delay.md) |
| M3 | C4 --stats-file（实验性） | [04-c4-stats-file.md](04-c4-stats-file.md) |
| M4 | 门禁扩展 + gate-5 新增 + 文档回写 | [05-testing-and-gates.md](05-testing-and-gates.md) §5 + 本文档 §3 |

## 2. 各里程碑任务清单 / 验收命令 / 准出证据

### M1（C3）

任务清单（按 02 分册 §3 顺序）：
1. `CompressMaxAttempts` 常量 + `pendingHint`/`compressAttempts` 字段 + `archiveKey`。
2. `New` 首扫置位；`compressAsync` 三置位点 + `noteCompressFailure` 账本记账 + retry/give-up 警告格式。
3. `compareArchive` 提取、`archiveFile` symlink 快照标志（`matchArchivesFlat` 既有 statFollow 判定处顺带记录，禁止第二次 stat——draft-2 B1/S15）、`evictExcess`/`cleanup` 返回幸存者、`maintainArchives`/`compressBacklog`（剪枝+在途豁免+单遍选择含 symlink 候选排除+清零+≤1 发起）。
4. T-C3-1~11 全族（含审计新增双向扫描/三置位路径/账本上界/min 等价性 + draft-2 B1/S15 新增 symlink 候选排除 T-C3-11）；既有 `TestCompress*`/`TestCleanup*` 断言同步（仅警告文本按规格 §4.5 更新 + `TestCleanupFlatSymlinkTargetMTime` 扩展标志断言，禁止改断言语义以外逻辑）。

验收命令：
```bash
go test ./internal/rotator -run "TestBacklog|TestUnifiedScan|TestCompress|TestCleanup|TestPendingHint|TestMinSelection|TestAttemptLedger" -count=1
go test ./... -count=1 && go test ./... -race -count=1        # Unix
bash scripts/gates/gate-1-memory.sh && bash scripts/gates/gate-2-zero-loss.sh   # 基线轮不回归
go test ./internal/rotator -bench "BenchmarkRotateBackpressure" -benchmem -run "^$" -count=5   # Unix
```
Windows：全量隔离口径（[05](05-testing-and-gates.md) §8）。

准出证据（归档到评审记录，以下同）：
- 双平台测试输出（T-C3 全族 PASS + 既有族回归 PASS）；
- `BenchmarkRotateBackpressure/Healthy|Backlog` 报告（Healthy Δallocs=0、扫描=0 白盒；Backlog N=10/100/1000 选择 Δallocs=0）；
- gate-1/gate-2 基线轮 PASS 日志；
- `-gcflags=-m` 检视记录（账本/字段无意外逃逸）。

### M2（C1）

任务清单（按 03 分册 §3 顺序）：`CompressDelay` 字段/旗标/M8 → 直压抑制 → 末元素判定+补压排除+在途跳过 → T-INT-1 判定表 26 行 → 重启恢复/清理交互测试钉住。

验收命令：
```bash
go test ./internal/rotator -run "TestCompressDelay|TestArchiveInteractionMatrix|TestValidate" -count=1
go test ./cmd -count=1
go test ./... -count=1 && go test ./... -race -count=1        # Unix
go test ./internal/rotator -bench "BenchmarkRotate$" -benchmem -run "^$" -count=5   # C1 on/off A/B（runABAlternating）
```

准出证据：T-C1 全族 + T-INT-1 26 行双平台 PASS；C1 关闭态与 M1 行为逐位一致（回归输出）；C1 开启健康态 Δallocs≤0 基准报告；gate-1/2 基线轮不回归。

### M3（C4）

任务清单（按 04 分册 §5 顺序）：旗标/M9a/M9b → 计数器 → 快照/派发/`writeLocked` 重构 → JSON v1 原子写/降级 → Close 等待 → 三零回归。

验收命令：
```bash
go test ./internal/rotator -run "TestStats" -count=1
go test ./... -count=1 && go test ./... -race -count=1        # Unix（-race 必须含 T-C4-8）
go test ./internal/rotator -bench "BenchmarkWriteWithStats|BenchmarkStatsSnapshot" -benchmem -run "^$" -count=5   # Unix
go build -gcflags=-m ./internal/rotator                      # 逃逸检视（只读）
```

准出证据：T-C4 全族双平台 PASS；A17 三零断言输出；`BenchmarkWriteWithStats` allocs=0 + A/B ≤5% 报告；`BenchmarkStatsSnapshot/Enabled` ≤25 allocs/事件 + 锁内段 ≤1µs 报告（draft-2 Q2/S17 精确化）；-race 全量绿；goroutine 泄漏断言绿。

### M4（门禁与文档回写）

任务清单：
1. gate-1 扩展（全开态轮 + **-b 5 清理变体轮**（Q4）+ 仅压缩积压轮）、gate-2 全开态两轮（-s 100 单文件对账轮 + **-s 10 切分变体轮**（Q3））（[05](05-testing-and-gates.md) §5.1/§5.2；draft-2 Q3/Q4/S18 同步）。
2. 新增 `scripts/gates/gate-5-performance.sh` 双层门禁（05 §5.3；风格对齐既有 gates；run-all 自动纳入核实）。
3. G6 基准族补齐收尾（若前序里程碑未全部落地）。
4. 双平台 CI 矩阵落地（05 §6：Windows 隔离名单显式打印；Unix -race）。
5. 文档回写清单（本文档 §3）逐项执行并评审。

验收命令：
```bash
bash scripts/gates/run-all.sh          # 全门禁含 gate-5，Unix
go test ./... -count=1 && go test ./... -race -count=1
# 既有 9 项冒烟（scripts/ 下既有冒烟入口，禁止改断言语义）
```

准出证据：run-all 全 PASS 日志（gate-1 各轮 RSS 值：基线/全开态/-b 5 清理变体/仅压缩积压；gate-2 各轮四重校验：基线/全开态 -s 100 对账/全开态 -s 10 切分变体；gate-3 三平台 / gate-4 覆盖率>80% / gate-5 双层逐基准中位数+回归百分比+A/A 噪声地板）；9 项冒烟 PASS；双平台 CI 矩阵绿；文档回写逐项 diff 评审记录。

## 3. 文档回写清单（实现阶段任务，本方案不执行）

| # | 目标文件/章节 | 回写内容 | 依据 |
|---|---|---|---|
| W1 | [docs/DESIGN.md](../DESIGN.md) §14.3 待确认问题第 2 行 | "v1 不补压（极简原则），v2 可考虑"决议**由 C3 取代**：改写为已决议（2026-12-19 D1，用户确认默认修复），指向 §4.4 新语义 | 规格 §2.1 / D1 |
| W2 | docs/DESIGN.md §4.4 压缩策略 | 补压/有界重试（上限 3）/pendingHint 门控/账本/verbose 三格式/Close 边界；skip-if-busy 语义更新为"跳过留待补压" | 规格 §4 |
| W3 | docs/DESIGN.md §4.3 清理策略 | 统一归档扫描触发 refine、清理先于补压、在途排除+占 1 名额不变声明、延迟中不豁免（D3） | 规格 §4.2/§5.5 |
| W4 | docs/DESIGN.md §3.2 Flags 表 | 新增 `--compress-delay`（bool/false/无短写/依赖 --compress）与 `--stats-file`（string/""/无短写/Experimental）两行 | 规格 §5.1/§6.1 |
| W5 | docs/DESIGN.md §5.1 Config Struct / §5.2 配置校验 | `CompressDelay`/`StatsFile` 字段；M8/M9a/M9b 规则 | 规格 §5.1/§6.1 |
| W6 | docs/DESIGN.md §12（v1 范围）与相关禁止项章节 | C4 实验性入 v1 范围声明；性能契约（[01](01-performance-contract.md)）作为新增实现纪律引用 | 规格 §6.7/§7.1 |
| W7 | README（项目根，用户文档） | 新增两旗标用法与示例；**已知限制**必须写明：①关停时待补压归档保持未压缩直至后续进程下一次切分（S9）；②C1 最新判定与清理共享 ModTime 已知限制（外部 touch/时钟回拨误判，R1/调研 G11）；③stats 文件首事件前不存在、快照间允许跳事件（最新胜出）、pending 为扫描时刻快照值；④`--stats-file` 实验性承诺**原文**（规格 §6.7） | 规格 §4.4/§5.3/§6.2/§6.3/§6.7 |
| W8 | README / docs 相关表述（口径修正建议，评审定稿） | ①"Apache 兼容"表述收窄为"仅 strftime pattern 六 token 子集兼容，CLI 参数面不兼容（-l/-t 短写语义相反）"；②"纯标准库"表述修正为"4 个直接依赖（cobra/pflag/validator/testify），零新增依赖、CGO_ENABLED=0 可交叉编译"（代码调研 TL;DR 实证） | 代码调研 G3/G5；硬约束②口径 |

回写纪律：W1–W8 均为实现阶段（M4）任务；每项须附评审记录；禁止在本方案阶段触碰 DESIGN.md/README。

## 4. 回滚预案（规格 §9.4 承接）

| 层级 | 触发 | 动作 |
|---|---|---|
| 变更集回滚（任一里程碑） | gate-1/gate-2 回归且无法在变更集内修复 | **必须整体回滚该变更集**（红线优先于功能价值，禁止带回归发布） |
| C3 回滚 | 补压语义缺陷需撤下 | 还原变更集即可——无 CLI 面残留、账本为进程内存无磁盘状态 |
| C1/C4 回滚（未采用） | 功能缺陷/方向变化 | 移除旗标与关联逻辑即完全回滚（opt-in 无用户依赖；延迟标记/计数器/statsBusy 均进程内存，零状态残留） |
| C4 已采用 | 契约需重设计 | 按实验性承诺在**下一主版本**重设计（§6.7 止损条款）；主版本内禁止破坏契约（只追加） |
| 本方案文档回滚 | — | 删除 docs/dev-plan/ 新增文件 + 还原 .agent-work 两份交付物修订即完全回滚（零项目代码修改） |

## 5. 风险登记

| # | 风险 | 级别 | 缓解 | 责任落点 |
|---|---|---|---|---|
| R-W | Windows 质量债隔离被误读为"Windows 全绿"：既有 6 失败测试 + 基准不可跑仍在 | 中 | 隔离名单 CI 日志显式打印（[05](05-testing-and-gates.md) §7）；新功能双平台真绿（D5）；债务修复属独立决策禁止顺手扩scope | M4 CI 落地 |
| R-C4 | C4 价值假设未验证 [A]，契约过早固化 | 中 | 实验性标注原文进 README（W7）；最小 8 字段+只追加+version；无采用信号时下一主版本止损重设计（用户签署接受，规格 §9.2） | M3/M4 |
| R-MT | ModTime 已知限制（调研 G11/R1）：外部 touch/时钟回拨误判最新归档，C1 放大影响面 | 低-中 | 与 cleanup 同口径同 DA-2 钳制（禁止第二套时间口径）；README 已知限制明示（W7）；T-C1-4 钉住 | M2 |
| R-H1 | pendingHint 置位点遗漏 → 积压永不补偿（正确性回归） | 中 | 失败出口全覆盖（含 openCompressPair/panic）+ T-C3-9 三路径钉住 + T-C3-8 双向断言 | M1 |
| R-LED | 账本剪枝误删在途 src 条目 → 重试计数复位（无界重试变体） | 中 | 剪枝豁免在途 src（[02](02-c3-compress-backlog.md) 步骤 6）+ T-C3-4 白盒断言 | M1 |
| R-LOCK | C4 快照/spawn 误入临界区 → Write 持锁段回归 | 中 | writeLocked 重构方案钉死（[04](04-c4-stats-file.md) 步骤 4）+ -gcflags=-m + T-C4-8 + gate-5 A/B | M3 |
| R-CLOSE | statsWg 注册晚于 Close.Wait → goroutine/.tmp 泄漏 | 中 | Add(1) 持 mu 先于解锁的注册协议（04 步骤 4）+ T-C4-6/8 竞态压测 | M3 |
| R-BUD | 手写 JSON 升级路径转义错误（Windows 反斜杠） | 条件触发 | 仅预算收紧时启用；golden 转义测试强制（04 §4） | 条件任务 |
| R-SCAN | 仅压缩无清理形态 .gz 无限累积 → 扫描/磁盘增长（用户配置固有） | 低 | pendingHint 消除健康态扫描；积压态 readdir≤1/切分；磁盘增长属"未配清理"既有语义，README 不新增承诺 | M1 |

（里程碑与发布分册完）