# 04 C4 实现分册：统计出口 --stats-file（P2，opt-in，实验性，里程碑 M3）

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §6（H6/H7/H8 已并入）；[性能审计](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) A/E/G 节；[决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) D4、S7/S8/S13/S16/S17；[性能契约](01-performance-contract.md) G1/G3/G4/G5。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：Q2/S17 阈值精确化（要点 3/5、步骤 4/5、§3/§4）；F4 措辞（计数器表 compressFailed 行）；D3 建议（步骤 3 出处标注 [审计 E]）；B6（§2 JSON 示例注）。Q1/S16 确认：步骤 4 事件派发实现描述即目标语义（锁内置标记、解锁后派发，晚于步骤 10 verbose），无需改动。
> 依赖：M2 准出后实施（事件派发点位于 M1/M2 定型的切分/压缩路径之后）。C4 契约级别为**实验性**（规格 §6.7，承诺原文必须进入用户文档，M4 回写）。

## 0. 设计要点（先读）

1. **默认关闭三零（G3）**：`StatsFile==""` 时事件点单分支短路——allocs=0、goroutine Δ=0、行为差异=0（stdout/stderr/归档产物逐字节一致）。
2. **计数器分工（H6）**：mu 保护普通 int64 vs atomic.Int64 按下表钉死；禁止在 Write 非切分路径引入任何 atomic RMW（G1）。计数器全部为 `Rotator` **值字段**（禁指针/禁接口实参，逃逸验证见 [01](01-performance-contract.md) §4）。
3. **锁内只做值拷贝（H7）**：≤80B 快照结构体按值拷贝（按当前快照字段布局核算：5×int64 + string 头 16B + time.Time 24B；新增字段须重新评审预算——Q2/S17），0 锁内堆分配，≤1µs；JSON 序列化、`filepath.Clean`、时间格式化、文件 IO、**go 语句**全部锁外。
4. **每事件瞬态 spawn（H8/S8）**：statsBusy CAS skip-if-busy，≤1 在途、0 常驻、**无排队结构**（禁止 channel/队列字段）；Close 经 statsWg 等待。
5. **v1 序列化 = json.Marshal（H8）**：≤25 allocs/事件（正确性优先，current_file 自动转义；Q2/S17 精确化）；预算收紧时的升级路径见 §4。
6. **事件仅两类（D4）**：切分事件、压缩尝试完成事件（成功/失败）。禁止启动写/周期写/信号写/网络出口；Close 不追加终态快照。

## 1. 计数器落位分工表（H6，规范性）

| 字段（提案名，全部新增于 `Rotator` struct，`internal/rotator/rotator.go`） | 类型 | 保护 | 写点 | 读点（快照拷贝） |
|---|---|---|---|---|
| `bytesWritten` | `int64` | mu | `Write` 内 `r.size += int64(n)` 旁追加 `r.bytesWritten += int64(n)`（一次整数加法 ~1–2ns、0 alloc；`r.size` 每切分归零，禁止复用为进程累计） | mu 锁内 |
| `rotations` | `int64` | mu | `rotate` 成功尾部（步骤 10 附近）+1 | mu 锁内 |
| `compressPending` | `int64` | mu | M1 `compressBacklog` 单遍选择的 pending 计数写入位（每扫描重算；两次扫描间不更新——S7 快照语义） | mu 锁内 |
| `compressSuccess` | `atomic.Int64` | atomic | 压缩 goroutine 成功路径（`compressStream` 返回 nil 后）Add(1)，锁外 | 快照点 Load()（mu 锁内或压缩 goroutine 短临界区内） |
| `compressFailed` | `atomic.Int64` | atomic | 全部失败出口 Add(1)：`openCompressPair` 失败（Write 调用方持锁路径内，低频——draft-2 F4 措辞修正）、`compressStream` err、panic 兜底（与 M1 `noteCompressFailure` 记账同点） | 同上 |
| `statsBusy` | `atomic.Bool` | CAS | 派发点 CAS(false,true)；写 goroutine 退出时 Store(false) | — |
| `statsWg` | `sync.WaitGroup` | — | 派发注册 / 写 goroutine Done；Close 等待 | — |

- 分工依据（审计 A 节）：前三个计数器的读写两侧均在 mu 内（Write 持锁、快照锁内拷贝），普通 int64 最便宜；success/failed 由不持 mu 的压缩 goroutine 更新，必须 atomic。禁止给前三个改用 atomic（Write 内 LOCK XADD 白付 5–20ns）；禁止给后两个改 mu 保护（拉长临界区）。
- 计数口径（规格 §6.3）：全部进程生命周期累计、重启归零、禁止持久化。**skip-if-busy 跳过不是压缩尝试**：不计 failed、不派发压缩事件（无尝试发生）；`openCompressPair` 失败计 1 次 failed（M1 已将其纳入账本记账，口径一致）。
- 常驻内存合计（G5）：3×int64 + 2×atomic.Int64 + 1×atomic.Bool + WaitGroup ≪1KB。

## 2. 逐步骤落点

### 步骤 1：旗标与 Config

- `internal/rotator/config.go` **新增** `StatsFile string`（注释：字面量路径，禁止 strftime 渲染；相对路径按进程工作目录解释；空=禁用）。
- `cmd/root.go`：`rootOptions` **新增** `statsFile string`；`registerFlags` **新增** `StringVar`（长写 `--stats-file`、无短写、默认 `""`，usage 标注 Experimental）；`buildConfig` 透传。
- 既有 9+1（M2 后 10）旗标零改动。

### 步骤 2：M9a/M9b 校验

- **M9b（Validate 静态阶段）**：`internal/rotator/validate.go` 常量组**新增** `ruleM9 = "M9b"` 与消息常量（风格同 `ruleM6`）；`validateConfigStructLevel` **新增**：`c.StatsFile != ""` 时取 `filepath.Base(c.StatsFile)`，对 `archiveBaseGlobs(c.Pattern)` 三变体逐一 `filepath.Match`，任一命中 → ReportError。`describeFieldError` 新增 case（附带 StatsFile 原值，M5 同款风格）。理由（规格 §6.1）：无条件保守，同时杜绝"stats 被清理误删"与"未来活跃文件名撞 stats 路径"两类时移碰撞；与 M5/M6 同哲学，静态可判定。
- **M9a（New 阶段，镜像 M3a）**：`internal/rotator/validate.go` **新增** `checkStatsFileDistinct(statsFile, initialFile, symlink string) error`——镜像 `checkSymlinkDistinct` 的绝对化比较模式：`StatsFile` 与 `StatsFile+symlinkTmpSuffix` 均禁止等于初始日志路径、`Symlink` 正式槽位、`Symlink+symlinkTmpSuffix` 临时槽位（symlink 为空时跳过对应比较）。复用 `symlinkTmpSuffix` 常量（`internal/rotator/symlink.go`，跨文件同值契约与 M3a 注释同款说明）。`internal/rotator/rotator.go` `New` 在 `checkSymlinkDistinct` 之后、任何文件操作之前调用。
- 消息契约：`ErrInvalidConfig` 包装、stderr 恰一行、前缀恰一次、exit(1)（cmd 层既有统一出口，零改动）。
- 测试：T-C4-5——M9b 三变体各至少 1 例（含 `.gz`/`.N` 形态与 cronolog 基名）；M9a 全槽位组合矩阵（stats=日志路径 / stats=日志路径.tmp 反向 / stats=symlink / stats+.tmp=symlink / stats=symlink.tmp / stats+.tmp=日志路径）；合法路径通过。
- 验证：`go test ./internal/rotator -run "TestValidate|TestStatsFile" -count=1`。

### 步骤 3：计数器累计点（侵入最小的三处修改）

- `internal/rotator/rotator.go` `Write`：`r.size += int64(n)` 旁追加 bytesWritten 累计（**修改**，1 行）。
- `rotate` 成功尾部：rotations+1（**修改**，1 行）。
- `internal/rotator/compress.go`：成功/失败出口 Add(1)（**修改**，与 M1 失败记账同点布设）；`internal/rotator/cleanup.go` `compressBacklog`：pending 写入位启用（M1 预留）。
- 关闭态成本说明：计数累计在关闭态仍进行（mu 下 int64 加法 ~1ns 级 [估计]，无出口成本；出处 [审计 E]（draft-2 D3 标注），该节判定不必强制短路）。三零断言口径 = 0 分配 / 0 goroutine / 0 外部行为差异，计数器内存写入不属行为差异（F6：行为差异 = 外部可观测行为——文件/stdout/stderr/goroutine）。
- 测试：T-C4-7（重启归零 + pending 快照语义）；`BenchmarkWriteWithStats` allocs=0（M4 门禁）。

### 步骤 4：快照结构与事件派发（核心）

- **新增文件** `internal/rotator/stats.go`：
  - `statsSnapshot` struct：8 字段对应 Go 值（version 常量、timestamp `time.Time`、5×int64、currentFile string），**字段声明序即 JSON 输出序**（json.Marshal 按声明序输出）：`version / timestamp / bytes_written / rotations / compress_success / compress_failed / compress_pending / current_file`，json tag 按规格 §6.3 蛇形命名。version 常量落位 `internal/rotator/constants.go`（**新增** `statsVersion = 1`）。
  - 快照方法 `statsSnapshotLocked() statsSnapshot`（假定持 mu）：纯值拷贝——3×mu-int64 直读 + 2×atomic.Load + `r.path` string 头拷贝（共享底层字节，不复制内容）+ 时间取 `r.now()`（尊重 `Config.Now` 测试注入）。**禁止**在此方法内做任何格式化/Clean/序列化。
  - 派发方法 `dispatchStats(snap statsSnapshot)`（**必须在 mu 解锁后调用**）：`statsBusy.CompareAndSwap(false,true)` 失败 → `statsWg.Done()` 后 return（见下注册协议）；成功 → `go` 语句启动写 goroutine（defer `statsBusy.Store(false)` + `statsWg.Done()`），goroutine 内执行步骤 5 序列化+原子写。
- **事件点接线与 spawn 移出临界区（H7，关键重构）**：
  - `Write`（`internal/rotator/rotator.go`）现为 `mu.Lock + defer mu.Unlock` 包住全部逻辑。**修改**为显式分段：`mu.Lock` → 调用**新增**私有方法 `writeLocked(p []byte) (int, error)`（原 Write 主体整体改名搬移，逻辑逐行不变）→ 持锁判定事件（见下）并在需要时做快照拷贝 + `statsWg.Add(1)` → `mu.Unlock` → 锁外 `dispatchStats(snap)`。错误路径同样经统一解锁段（禁止 defer 与显式解锁混用导致双解锁）。
  - 切分/同步失败事件的锁内判定：事件点（rotate 尾部、`compressAsync` 的 openCompressPair 失败分支——两者均在 Write 持锁段内执行）置 mu 保护的本地事件标记（提案：`statsEventPending bool` 字段，仅 `StatsFile != ""` 时置位，关闭态零写入）；`Write` 解锁前检查并清零该标记，true 则拷贝快照 + Add(1)。一次 Write 内多事件合并为一份快照（最新值胜出，规格 §6.4 允许丢弃中间快照）。
  - 压缩 goroutine 完成事件（`internal/rotator/compress.go` goroutine 尾部，不持 mu）：`mu.Lock` → 拷贝快照 + `statsWg.Add(1)` → `mu.Unlock` → 锁外 `dispatchStats`。短临界区仅值拷贝，与心跳 flusher 同量级。
  - **statsWg 注册协议（Close 竞态防护，规范性）**：`Add(1)` 必须在持 mu 段内完成、先于解锁；CAS 失败方在锁外立即 `Done()`。理由：Close 步骤 a 需获取 mu 才能置 closed，任何已通过 closed 检查的 Write 必在解锁前完成 Add——Close 的 `statsWg.Wait` 不可能先于注册返回，杜绝"Close 后仍有 stats goroutine 写 .tmp"泄漏。禁止改用 `statsWg.Go`（其内部 Add 发生在 spawn 时点，无法保证先于 Wait）。
  - 逃逸验证（强制）：`go build -gcflags='-m' ./internal/rotator` 确认快照构造无锁内 heap 分配、go 语句闭包逃逸归属锁外语句；`BenchmarkStatsSnapshot/Enabled` 锁内段单独计时佐证 ≤1µs（draft-2 Q2/S17 精确化）。
- 测试：T-C4-1（事件后文件存在、8 字段齐全类型正确 version=1、字段序钉住）、T-C4-6（慢写注入下事件跳过不排队 + Close 等待）、T-C4-8（新增：临界区无逃逸/无 IO 白盒 + Close 与并发 Write/压缩完成的竞态压测，-race）。
- 验证：`go test ./internal/rotator -run "TestStats" -count=1; go test ./internal/rotator -race -run "TestStats" -count=1`（-race Unix）。

### 步骤 5：JSON v1 序列化与原子写（goroutine 内，全部锁外）

- `internal/rotator/stats.go` 写流程（规格 §6.5）：
  1. 时间格式化：快照 timestamp 强制 UTC（`r.now()` 结果再 `.UTC()`，与 `--local-time` 无关）、RFC3339 秒精度（`time.RFC3339` layout，秒精度由 time.Time 截断到秒保证——快照点 `.Truncate(time.Second)` 在锁内为纯算术，或锁外格式化前截断，实现任选）。
  2. `current_file` 规整：`filepath.Clean(snap.currentFile)`（锁外，分配允许）。
  3. `json.Marshal` 快照 struct（v1 方案，≤25 allocs/事件；新增 import 仅 `encoding/json`、`time`，go.mod/go.sum 零变更）。
  4. 写 `<path>.tmp`：`os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, filePerm)`（复用 `filePerm`=0644 与 `symlinkTmpSuffix`=".tmp" 同值契约）。
  5. `os.Rename(tmp, path)` 原子替换（复用 symlink_unix 的 .tmp+Rename 模式；Windows 上覆盖既有目标为标准库支持语义，读者持句柄致失败按第 6 条降级，禁止视为致命）。
  6. 任一环节失败：best-effort `os.Remove(tmp)` 清残留 + `r.warnf("stats write %s: %v", path, err)`（前缀由 `MsgPrefix` 提供，恰一行、仅 -v）；禁止影响主路径/退出码；无重试账本，下一事件自然重试。
- **失败注入点（提案）**：`internal/rotator/stats.go` 包级 `var statsRename = os.Rename`（镜像 `ioCopy` 模式，`internal/rotator/compress.go`；同包测试串行纪律同样适用）；坏目录/tmp 被占用场景走真实文件系统构造（禁止 mock 文件系统）。
- 测试：T-C4-2（并发读者任意时刻完整可解析，禁止半截 JSON）、T-C4-3（坏目录 / tmp 被占 / statsRename 注入失败：主路径继续、退出码不变、verbose 恰一行 `rotatelogs: stats write <path>: <err>`、.tmp 无残留）。
- 验证：`go test ./internal/rotator -run "TestStatsAtomic|TestStatsFailure" -count=1`。

### 步骤 6：Close 等待

- `internal/rotator/rotator.go` `Close`（**修改**）：在既有 `compressWg.Wait()` 之后追加 `statsWg.Wait()`（仅 `StatsFile != ""` 时执行；禁用时 Close 逐字节不变）。顺序论证：压缩事件的 statsWg.Add 发生在压缩 goroutine 退出前 → `compressWg.Wait` 返回时全部压缩侧注册已完成 → 其后 `statsWg.Wait` 覆盖全部在途快照写。等待失败不改变退出码（快照写失败本就仅 verbose）。
- Close 不追加终态快照事件（规格 §6.2）；在途压缩的终态由压缩完成事件覆盖。
- 测试：T-C4-6（Close 等待在途写、无 .tmp 泄漏、重复 Close 幂等）；goroutine 泄漏断言（测试收尾 `runtime.NumGoroutine` 回到基线）。

### 步骤 7：cmd 层与文档面

- `cmd/root.go` 无需新增运行逻辑（配置透传即全量接线）；pump/OBS-N1 **零改动**。
- CLI 示例（允许出现在文档/测试，规格 §6.7）：

```bash
myapp 2>&1 | rotatelogs -s 100 --compress --compress-delay \
  --stats-file /var/log/myapp/stats.json --verbose \
  '/var/log/myapp/app-%Y-%m-%dT%H.log'
```

- JSON v1 输出示例（字段序钉住，T-C4-1 golden 断言；**示例值仅演示，契约以规格 §6.3 字段表为准**——draft-2 B6）：

```json
{"version":1,"timestamp":"2026-12-19T08:30:00Z","bytes_written":104857600,"rotations":12,"compress_success":11,"compress_failed":1,"compress_pending":2,"current_file":"/var/log/myapp/app-2026-12-19T08.log"}
```

## 3. 测试映射（规格 §8.3 + 审计新增）

| 测试族（提案函数名，落位新文件 `internal/rotator/stats_test.go`；cmd 层校验用例入既有 cmd 测试族） | 覆盖 | 关键断言 | 平台 |
|---|---|---|---|
| T-C4-1 `TestStatsEventWrite` | A14 | 切分/压缩事件后文件存在、合法 JSON、8 字段类型/序/version=1；首事件前文件不存在 | Win+Unix |
| T-C4-2 `TestStatsAtomicConcurrentRead` | A15 | 并发读者任意时刻完整解析 | Win+Unix |
| T-C4-3 `TestStatsFailureDegrade` | A16 | 坏目录/tmp 被占/statsRename 注入：主路径继续+退出码不变+恰一行格式+.tmp 清理 | Win+Unix |
| T-C4-4 `TestStatsDisabledZeroCost` | A17/G3 | 三零：0 分配（基准）/0 goroutine/输出与产物逐字节对照基线 | Win+Unix |
| T-C4-5 `TestStatsFileValidation` | A18 | M9a 槽位矩阵 + M9b 三变体；exit(1)/恰一行 | Win+Unix |
| T-C4-6 `TestStatsSkipBusyAndClose` | A19 | 慢写注入跳过不排队；Close 等待；无泄漏；幂等 | Win+Unix |
| T-C4-7 `TestStatsCounterSemantics` | A20 | 重启归零；pending 为最近扫描值（压缩事件携带上次扫描值） | Win+Unix |
| T-C4-8 `TestStatsCriticalSectionAndCloseRace`（审计新增） | G4/H7 | -gcflags=-m 逃逸结论复核（构建期断言或评审清单）+ Close×并发 Write×压缩完成竞态压测（-race Unix） | Win+Unix（-race Unix） |
| 基准（M4 消费） | G1/G3/G4 | `BenchmarkWriteWithStats`（allocs=0 硬断言 + A/B ≤5%）、`BenchmarkStatsSnapshot/Disabled`、`/Enabled`（≤25 allocs/事件；锁内段单独计时 ≤1µs） | 见 [05](05-testing-and-gates.md) |

## 4. 升级路径（预算收紧时，条件触发）

- 触发条件：gate-5 或评审要求每事件 allocs 从 ≤25 收紧至 ≤8（draft-2 Q2/S17 精确化）。
- 方案（审计 E 节）：弃 json.Marshal，改**手写 append**——单 `[]byte` 缓冲 + `strconv.AppendInt` + `strconv.AppendQuote`，固定 8 字段按声明序拼接；目标 ≤8 allocs（含 spawn 2–3）。
- **强制配套**：golden 转义测试——`current_file` 为任意用户路径，必须覆盖 Windows 反斜杠路径（`C:\logs\app.log`）、双引号、控制字符、非 UTF-8 字节序列；golden 样例逐字节比对 json.Marshal 输出（正确性等价证明）。**Windows 反斜杠路径必测**（手写转义是正确性风险 highest 的点）。
- 禁止：常驻复用 bytes.Buffer/Encoder（跨事件状态与瞬态 goroutine 模型冲突，审计 E 节明确不推荐）；字段演进仍受只追加规则约束（规格 §6.6）。
- 升级属实现级替换，不改 JSON 契约、不改事件模型，无需重开 D4。

## 5. 实现顺序与验证

| 序 | 内容 | 验证命令 |
|---|---|---|
| 1 | 步骤 1+2（旗标/M9a/M9b）+ T-C4-5 | `go test ./internal/rotator -run "TestValidate|TestStatsFile" -count=1; go test ./cmd -count=1`（Win 隔离口径见 05） |
| 2 | 步骤 3（计数器）+ T-C4-7 | `go test ./internal/rotator -run "TestStatsCounter" -count=1` |
| 3 | 步骤 4（快照/派发/Write 重构）+ T-C4-1/8 | `go test ./internal/rotator -run "TestStats" -count=1`；逃逸复核 `go build -gcflags=-m ./internal/rotator`（检视输出，不改文件） |
| 4 | 步骤 5（序列化/原子写/降级）+ T-C4-2/3 | `go test ./internal/rotator -run "TestStatsAtomic|TestStatsFailure" -count=1` |
| 5 | 步骤 6（Close）+ T-C4-6 | `go test ./internal/rotator -run "TestStatsSkipBusy" -count=1` |
| 6 | 全量回归 + T-C4-4 三零 + 基准 | `go test ./... -count=1`（Win 隔离）；Unix `-race` 全量；`go test ./internal/rotator -bench "BenchmarkWriteWithStats|BenchmarkStatsSnapshot" -benchmem -count=5`（Unix） |

准出条件见 [README](README.md) §3 M3 行与 [06-milestones-and-rollout.md](06-milestones-and-rollout.md)。

（C4 分册完）