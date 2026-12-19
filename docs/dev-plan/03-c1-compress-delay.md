# 03 C1 实现分册：延迟压缩 --compress-delay（P1，里程碑 M2）

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §5（H4/H5 已并入）、§4.6；[性能审计](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) C/D 节；[决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) D2/D3、S1/S5/S6/S12；[性能契约](01-performance-contract.md) G2。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：Q2/S17 阈值精确化（步骤 4 Δns 预算）；上游规格/决策日志升 draft-3。
> **依赖（强制）**：必须在 M1（C3）准出后实施。C1 的补压排除依赖 M1 的统一扫描（`maintainArchives`/`compressBacklog`）与候选选择骨架；M1 已为 C1 预留"延迟中排除"参数位（见 [02-c3-compress-backlog.md](02-c3-compress-backlog.md) 步骤 6）。

## 0. 设计要点（先读）

1. **直压抑制是删调用，不是加逻辑（H4）**：`CompressDelay=true` 时 rotate 步骤 8 不再对刚切分文件调用 `compressAsync`。负成本——省一次 CAS+双 open+spawn+gzip 整套瞬态开销；步骤 8 处仅多一个布尔分支。C1 开启健康态 rotate Δallocs/op **≤0**（G2）。
2. **最新判定 = 全序末元素（D2/S6，H5）**：与 cleanup 完全同源——统一扫描集合（**含 .gz 形态**）按 `sortByModTime` 全序（DA-2 钳制后 ModTime 升序 → 同刻被钳制者在前 → name 升序）排列后的最后一个元素。禁止第二套时间口径、禁止为"最新"单独再排序或建副本。
3. **零额外排序的取端策略（H3/H5）**：MaxBackups>0 复用 `evictExcess` 已排序尾部切片直接取 `files[len-1]`；MaxBackups=0 且 C1 on 时做**单次** `sortByModTime` 原地排序，同时取首（补压候选）/末（延迟排除）两端。判定与补压选择必须同遍/同次排序完成。
4. **在途 src 跳过语义（H5，正确性关键）**：全序末元素若恰为在途压缩的 src（`rec.src`），该文件本就不可再压缩——延迟豁免对其为空操作，**必须跳过而非误判"无候选"**：其余未压缩归档照常参与补压 FIFO。实现以本轮单快照 + 同一份 rec 比对（零分配），禁止二次 stat/readdir。同理，末元素为 `.gz` 时豁免为空操作（S6，禁止解压）。
5. **无状态重启恢复（D2）**：禁止持久化延迟标记。重启后按同一口径重新判定；追加打开活跃文件不产生新归档；唯一未压缩归档保持延迟中直至下次切分。
6. **清理交互零改动（D3）**：延迟中归档不豁免清理（命中即删）、正常计入 MaxBackups 名额（名额预留仅属在途 {src,gz} 对）；删除后次新未压缩归档下轮扫描自然成为新"延迟中"，无需任何额外动作。
7. **在途不可中断（规格 §5.6，表 C7r）**：延迟判定仅作用于压缩发起时刻；在途 src 中途成为最新时禁止中断该压缩。

## 1. 逐步骤落点

### 步骤 1：Config 字段

- 落点：`internal/rotator/config.go` `Config` struct，**新增** `CompressDelay bool`（建议置于 `Compress` 字段之后；无 validate tag，跨字段依赖走 M8）。注释必须写明"opt-in，默认 false；必须与 Compress 同时为 true（M8）"。
- 关闭态契约：`CompressDelay=false`（零值）时全部行为与 M1 定型后逐位一致。
- 测试：T-C1-5（M8）+ 既有 config 测试族回归。

### 步骤 2：CLI 旗标注册与透传

- 落点：`cmd/root.go`：
  - `rootOptions` struct **新增** `compressDelay bool` 字段。
  - `registerFlags` **新增** `BoolVar` 注册：长写 `--compress-delay`、**无短写**（规格 §5.1 禁止新增短写）、默认 false；usage 文案必须含"requires --compress"提示与"最新归档保持未压缩"语义。
  - `buildConfig` **新增**一行透传 `CompressDelay: o.compressDelay`。
- 禁止：改动既有 9 旗标的类型/默认值/短写；隐式开启 `--compress`（S1 明确拒绝该替代语义）。
- 验证：`go test ./cmd -run TestFlags -count=1`（既有旗标族；新增旗标断言并入 T-C1-5 同族）。

### 步骤 3：M8 跨字段校验

- 落点：`internal/rotator/validate.go`：
  - 常量组**新增** `ruleM8 = "M8"`、`msgM8 = "--compress-delay requires --compress"`（与 `ruleM1`–`ruleM7` 同组、同注释风格）。
  - `validateConfigStructLevel` **新增**判定：`c.CompressDelay && !c.Compress` → `sl.ReportError(c.CompressDelay, "CompressDelay", "CompressDelay", ruleM8, "")`。
  - `describeFieldError` **新增** `case ruleM8: return msgM8`（M1/M2 同款无值风格；消息即规格 §5.1 钉住的 stderr 文本，cmd 层加 `MsgPrefix` 前缀恰一次、恰一行、exit(1)）。
- 测试：T-C1-5——`--compress-delay` 无 `--compress` 必须 exit(1)、stderr 恰一行 `rotatelogs: --compress-delay requires --compress`；`--compress --compress-delay` 合法通过；库层 `Config.Validate()` 返回 `ErrInvalidConfig`（复用既有 validate 测试的双层断言模式）。
- 验证：`go test ./internal/rotator -run TestValidate -count=1; go test ./cmd -run "TestCompressDelay" -count=1`。

### 步骤 4：直压抑制（删调用）

- 落点：`internal/rotator/rotator.go` `rotate` 步骤 8，**修改**条件：`r.cfg.Compress` → `r.cfg.Compress && !r.cfg.CompressDelay`。被抑制的刚切分文件即最新归档，保持未压缩；下轮切分产生更新归档后降级为待补压（由步骤 5 的候选选择自然实现，无降级动作代码）。
- 性能断言：C1 on 相对 C1 off（同为 Compress=true）健康态 rotate Δallocs ≤0、Δns 为负或噪声内（直压整套移除）；C1 off 分支仅多一次布尔判断，计入 G2 Δns≤5ns 总预算（draft-2 Q2/S17 精确化）。
- 测试：T-C1-1（连续 N 次切分，任一时刻全序最新未压缩归档未被压缩）；T-C3-7 回归（Compress=false 零变化）。
- 验证：`go test ./internal/rotator -run "TestRotate|TestCompressDelay" -count=1`。

### 步骤 5：最新判定与补压排除（接入 M1 骨架）

- 落点：`internal/rotator/cleanup.go`（M1 新增的 `compressBacklog`，签名扩展为接受 C1 开关——直接读 `r.cfg.CompressDelay` 亦可，实现任选其一，语义不变）：
  - `CompressDelay=true` 时确定延迟排除目标 = 本轮扫描幸存者全序**末元素**：
    - sorted=true（MaxBackups>0，`evictExcess` 已排序尾部）：取 `files[len(files)-1]`，零排序零分配。
    - sorted=false（MaxBackups=0）：先做**一次** `sortByModTime(files)` 原地排序（M1 中 C1 off 走 O(N) min 的分支在此改走排序），随后首端供补压选择、末端供延迟排除——一次排序两用，禁止两次排序。
  - 候选资格判定（M1 单遍选择内追加一个条件）：候选 ≠ 延迟排除目标（按 dir/name 比对，零分配）。**注意**：排除判定必须放在 `.gz`/已放弃过滤**之后**语义仍正确——末元素为 `.gz` 或已放弃时，其对未压缩候选集无实际排除效果（空操作），不得因此误判"无候选"。
  - **在途 src 跳过（H5）**：`matchArchives` 已将在途 src 排除出扫描集合，故"末元素恰为在途 src"实际形态为：全序（含在途视图）最新者是在途 src，而扫描集合末元素是次新未压缩归档。实现口径钉住：**延迟豁免只作用于扫描集合末元素**；在途 src 完成压缩后变为 .gz，下轮扫描末元素自然前移。若实现选择在判定前以 rec 比对补齐"逻辑全序"（审计 D 节建议），必须保证与"扫描集合末元素"口径在表 C 全部行上等价，并由 T-C1-4 等价性测试钉住。两种实现取其一，禁止混用。
  - pending 计数口径：延迟中归档**不计入** `compress_pending`（候选集口径，规格 §6.3/§4.4）；pending==0 清零 `pendingHint` 的逻辑不变（M1）。
- 边界确认：`removeExpired` 先行过滤不破坏切片序（files[:0] 原地过滤保序）；`evictExcess` 删除最旧段后保留尾部仍全序——末元素判定在两条清理路径后均成立。
- 测试：T-C1-2（停止切分并等在途完成后，次新及更旧全部 .gz）、T-C1-4（tie-break/DA-2 钳制一致性：同 ModTime name 字典序最大者为最新；被钳制者禁止判为最新；末元素与全序排序等价、可重复）、T-INT-1 表 C 全 14 行（含 C1r/C2r/C7r/C8r/C13r）。
- 验证：`go test ./internal/rotator -run "TestCompressDelay|TestArchiveInteraction" -count=1`。

### 步骤 6：重启恢复（零新增代码 + 测试钉住）

- 语义由既有机制自然成立，本步骤**禁止**新增任何恢复逻辑：
  - 账本/延迟标记均为进程内存（M1），重启即空；`New` 内 `pendingHint.Store(true)`（M1 置位点 a）保证首次切分触发扫描，按同一口径重新判定延迟中。
  - 追加打开活跃文件（O_APPEND 幂等）不产生新归档、不触发扫描，延迟判定不受影响。
  - 唯一未压缩归档：扫描后为全序末元素 → 延迟中保持，pending=0 → pendingHint 清零 → 后续无切分则零扫描（健康态承诺保持）。
- 测试：T-C1-6——预置归档集重启后最新未压缩归档保持未压、次新获补压；唯一归档场景；重启前 C1 关闭期遗留 .gz 为最新时的空操作场景（S6）。
- 验证：`go test ./internal/rotator -run "TestCompressDelayRestart" -count=1`。

### 步骤 7：清理交互确认（零代码改动 + 测试钉住）

- D3 三条全部由既有 cleanup 机制保证，**禁止**为延迟中归档增加豁免/预留分支：命中即删（`removeExpired`/`evictExcess` 不感知延迟状态）；延迟中计入 MaxBackups 名额；删除后次新自然递补。
- 测试：T-INT-1 行 C2r（延迟中命中即删）、C4r（待补压命中先删不压）、C13r/C14r（已放弃×延迟双重排除/删除+账本剪枝）；A12 全量。
- 验证：`go test ./internal/rotator -run "TestArchiveInteraction|TestCleanup" -count=1`。

## 2. 测试映射（规格 §8.3 + 审计新增）

| 测试族（提案函数名） | 覆盖 | 关键断言 | 平台 |
|---|---|---|---|
| T-C1-1 `TestCompressDelayLatestUncompressed` | A7 | 连续 N 切分任一时刻最新未压缩归档未被压缩 | Win+Unix |
| T-C1-2 `TestCompressDelaySecondNewestCompressed` | A8 | 停止切分+等在途后次新及更旧全 .gz | Win+Unix |
| T-C1-3 `TestCompressDelayTailAcrossRotation` | A9 | 持开最新归档跨 ≥2 次切分读到全部字节 | Win+Unix |
| T-C1-4 `TestCompressDelayTieBreak` | A10 | 同 ModTime/DA-2 钳制下末元素判定与 cleanup 全序一致、可重复；在途 src 跳过语义等价 | Win+Unix |
| T-C1-5 `TestCompressDelayValidation` | A11 | M8 exit(1)/stderr 恰一行/前缀恰一次；合法组合通过 | Win+Unix |
| T-C1-6 `TestCompressDelayRestartRecovery` | §5.4 | 重启重判定/唯一归档/追加打开不扰动 | Win+Unix |
| T-INT-1 `TestArchiveInteractionMatrix` | A12/A13 | 判定表 26 行逐行用例（表 A4+B8+C14；建议表驱动，行号即子测试名） | Win+Unix |
| 基准（M4 门禁消费） | G2 | `BenchmarkRotate` C1 on/off 同进程 A/B（Unix）：Δallocs≤0 | Unix |

测试纪律（D5/规格 §8.1）：禁止 t.Skip；禁止 Unix 权限/句柄语义假设；失败注入用 `ioCopy` 式包级注入点（`internal/rotator/compress.go`），禁止 mock 文件系统；时间场景用 `Config.Now` 注入 + `os.Chtimes` 摆布 ModTime（DA-2 钳制场景）。

## 3. 实现顺序与验证

| 序 | 内容 | 验证命令 |
|---|---|---|
| 1 | 步骤 1+2+3（字段/旗标/M8），先钉校验面 | `go test ./internal/rotator -run TestValidate -count=1; go test ./cmd -count=1`（Windows 需按 [05](05-testing-and-gates.md) 隔离既有 6 失败测试） |
| 2 | 步骤 4（直压抑制）+ T-C1-1 | `go test ./internal/rotator -run "TestCompressDelayLatest" -count=1` |
| 3 | 步骤 5（末元素判定+排除+在途跳过）+ T-C1-2/4 | `go test ./internal/rotator -run "TestCompressDelay|TestMinSelection" -count=1` |
| 4 | T-INT-1 判定表 26 行全量 | `go test ./internal/rotator -run TestArchiveInteractionMatrix -count=1` |
| 5 | 步骤 6/7 测试钉住 + T-C1-3/5/6 | `go test ./internal/rotator -run "TestCompressDelay" -count=1` |
| 6 | 全量回归 + 双平台 | `go test ./... -count=1`（Win 隔离口径见 05）；Unix `-race`；C1 on/off A/B 基准 |

准出条件见 [README](README.md) §3 M2 行与 [06-milestones-and-rollout.md](06-milestones-and-rollout.md)。

（C1 分册完）