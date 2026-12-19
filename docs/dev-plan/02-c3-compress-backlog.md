# 02 C3 实现分册：压缩积压补偿（P0，里程碑 M1）

> 版本: draft-2 | 日期: 2026-12-19
> 上游依据: [规格 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-spec.md) §4（H1/H2/H3 已并入）；[性能审计](../../.agent-work-b652f803/research/2026-12-19-rotatelogs-performance-audit.md) B/C/F 节；[决策日志 draft-3](../../.agent-work-b652f803/specs/2026-12-19-rotatelogs-compression-observability-decision-log.md) D1/D2、S2/S3/S4/S9/S10/S11/S12/S15；[性能契约](01-performance-contract.md) G2/G5。
> **draft-2 修订依据**: 任务 #10 审计/评审 + Leader Q1–Q6 决议（2026-12-19）。落点：B1/S15（P0）——步骤 5 新增 archiveFile symlink 快照标志、步骤 6.2 候选资格显式排除 symlink + 前提句按代码事实修正、§2 新增 T-C3-11；Q5 定稿（步骤 1）；Q2/S17 阈值精确化（§4）。
> 改动性质标注：**新增** / **修改** / **删除**。所有既有符号名经 Read 核实；新符号名为本方案提案（实现时可按评审微调命名，语义不得变）。

## 0. 设计要点（先读）

1. **pendingHint 门控（H1，强制）**：`atomic.Bool`。三置位点 = (a) 进程启动首扫（`New` 内 Compress=true 时置 true，首次切分触发首扫，覆盖上一进程遗留归档，保 D2 重启恢复）；(b) `compressAsync` skip-if-busy CAS 失败分支；(c) 压缩失败（含 `openCompressPair` 失败、`compressStream` 返回 err、panic 兜底、达上限放弃——失败置位点必须覆盖**全部产生未压缩归档的失败出口**，置位点遗漏是正确性风险）。清零点 = 统一扫描确认 pending=0 后 `Store(false)`。
2. **扫描触发 refine（S10）**：rotate 步骤 9 条件由 `MaxBackups>0 || MaxAge>0` 改为 `(MaxBackups>0 || MaxAge>0) || (Compress && pendingHint.Load())`。承诺：**仅 --compress 无清理的健康态零新增扫描**（首扫除外）；三者全关零扫描不变。
3. **账本懒创建（H2）**：nil 直至首次压缩失败；每扫描剪枝；条目上界=扫描归档数；健康态 allocs=0。**剪枝豁免在途 src**（在途源文件被 `matchArchives` 排除出扫描集合，若按字面剪枝会误删其失败计数导致重试计数复位——必须保留 `rec.src` 对应条目）。
4. **排序复用边界（H3）**：MaxBackups>0 复用 `evictExcess` 已排序切片（零额外排序）；MaxBackups=0 时 C1 off 用同比较器 O(N) min 选择、C1 on 单次原地排序取两端（M2 落实）。禁止排序副本切片；候选选择与 pending 计数单遍完成。
5. **每扫描补压 ≤1**（S4 FIFO 最旧优先）；补压复用 `compressAsync` 同一入口（CAS 单并发、瞬态缓冲、零新增常驻，审计 F 节确认无回归）。
6. **Close 语义不变**（S9）：Close 禁止发起新补压，仅等待在途（既有 `compressWg.Wait`）；关停时待补压归档保持未压缩（已知限制，M4 写入 README）。

## 1. 逐步骤落点

### 步骤 1：重试上限常量

- 落点：`internal/rotator/constants.go`，**新增** `CompressMaxAttempts = 3`（与 `gzSuffix`/`seqSeparator` 契约常量同组管理；**已定稿**（Q5，Leader 批准 2026-12-19）：调值须重新评审，禁止改无界；§4.5 verbose 格式字面中的 3 与本常量绑定，调值必须同步格式与测试——D2b）。
- 测试：T-C3-3 以常量驱动断言"恰 3 次后放弃"。
- 验证：`go test ./internal/rotator -run TestCompressMaxAttempts -count=1`（新增测试，见 §2 映射）。

### 步骤 2：Rotator 新字段

- 落点：`internal/rotator/rotator.go` `Rotator` struct，**新增**两个字段：
  - `pendingHint atomic.Bool`——置位方含异步压缩 goroutine（不持 mu），必须 atomic；读方为 rotate（持 mu）与 `New`。
  - `compressAttempts map[archiveKey]int`——重试账本，mu 保护（见步骤 6 并发论证），懒创建。`archiveKey` 为**新增**结构体键 `struct{ dir, name string }`（落位 `internal/rotator/cleanup.go`，与 `archiveFile` 的 dir/name 字段同构）：键与归档全路径一一对应（快路径 dir+基名；回退路径 dir=""、name=全路径），语义等价于审计假设的 `map[string]int`，但**选择侧查账本零字符串拼接分配**（严格优于 H2 预算口径：失败态记账 ≤1 次路径分解/失败，选择侧零 Join）。此为实现级细化，登记于决策日志 S11。
- 禁止：指针字段、接口字段、eagerly make（[性能契约](01-performance-contract.md) P3；逃逸验证 `-gcflags=-m`）。
- 测试：T-C3-4 白盒断言健康态 `compressAttempts == nil`。

### 步骤 3：启动首扫置位（置位点 a）

- 落点：`internal/rotator/rotator.go` `New`，**修改**：成功路径（flusher 启动前的字段初始化段）当 `cfg.Compress` 时 `r.pendingHint.Store(true)`。
- 语义：不在 New 内做任何扫描（启动零新增 IO）；首扫发生在首次切分的步骤 9。上一进程"已放弃"归档因账本重启为空而重新成为候选（D2/规格 §4.3）。
- 测试：T-C3-5（放弃后重启恢复）、T-C3-9 重启路径（预置遗留未压缩归档 → 新进程首次切分必须触发扫描并补压）。
- 验证：`go test ./internal/rotator -run "TestBacklogRestart" -count=1`。

### 步骤 4：skip-if-busy 与失败置位（置位点 b/c）+ 账本记账

- 落点：`internal/rotator/compress.go` `compressAsync`，**修改**三处：
  1. CAS 失败分支（现 `r.warnf("compress busy, skipping %s", path)` 处）：追加 `r.pendingHint.Store(true)`。既有 warning 文本不变（规格 §4.5 第一行）。
  2. `openCompressPair` 失败分支：追加置位 + 账本记账（见下）。打开失败同样留下未压缩归档，属失败出口全覆盖（H1 风险缓解的保守落实）。
  3. goroutine 内 `compressStream` 返回 err 分支与 panic 兜底分支：追加置位 + 账本记账。
- 账本记账（**新增**私有方法 `noteCompressFailure(path string)`，落位 compress.go）：
  - `r.mu.Lock()` → 账本 nil 则 make（懒创建点，仅此一处）→ 以 `filepath.Dir/Base` 分解 path 构造 `archiveKey` → 计数 +1 → 读取累计 n → `r.mu.Unlock()`。
  - 临界区仅一次 map 操作，无 IO、无序列化；调用方为低频异步压缩 goroutine（失败才发生），对 Write 持锁段的争用可忽略（与心跳 flusher 同量级）。**禁止**在锁内输出 warning。
  - 锁外按 n 输出 verbose（`warnf`）：n<3 → `compress retry <path> (attempt <n>/3): <err>`；n≥3 → `compress give up <path> after 3 attempts: <err>`（规格 §4.5，`<n>` 为本次失败后累计次数 1 或 2；前缀由 `MsgPrefix` 提供，恰一行）。
  - 置位 `r.pendingHint.Store(true)`（锁外，atomic）。
  - 成功路径不计账、不清账（成功归档的条目由下轮扫描剪枝移除——文件已变 .gz，源路径不在扫描集合）。
- **修改**既有失败 warning：`compress %s: %v` 失败行由 retry/give-up 两格式取代（D1 默认修复例外范围内）。既有 `TestCompress*` 若断言旧文本，实现时同步更新断言至规格 §4.5（列为 M1 任务，禁止改断言语义以外的既有测试逻辑）。
- 测试：T-C3-3（上限/格式钉住）、T-C3-9 skip 路径与失败路径（注入点复用 `ioCopy` 包级替换模式，`internal/rotator/compress.go` L28；禁止 mock 文件系统）。
- 验证：`go test ./internal/rotator -run "TestCompress" -count=1`（既有族 + 新增族全跑）。

### 步骤 5：比较器提取与 cleanup 返回幸存者

- 落点：`internal/rotator/cleanup.go`：
  - **修改** `archiveFile`：**新增** `symlink bool` 字段（draft-2 B1/S15）；**修改** `matchArchivesFlat`：在既有 `fi.Mode()&os.ModeSymlink != 0` / statFollow 判定处顺带记录该标志（`archiveFile{..., symlink: true}`），**禁止为判定新增第二次 stat**（单快照纪律）。清理行为逐位不变：归档形状 symlink 仍纳入清理候选、命中即删链接本身（D3，禁止据此改动 cleanup 删除逻辑）；该标志仅供补压候选资格判定消费（步骤 6.2）。
  - **新增** `compareArchive(a, b archiveFile) int`：把 `sortByModTime` 内匿名比较器（mod.Compare → clamped 优先 → strings.Compare(name)）提取为包级函数；**修改** `sortByModTime` 改为调用它。行为逐位不变（DA-2 tie-break 保持），由既有 cleanup 等价性测试 + 新增 min 等价性测试钉住。
  - **修改** `evictExcess`：返回保留尾部 `[]archiveFile`（删除 `candidates[:n]` 后返回 `candidates[n:]`；n≤0 时原样返回）。删除逻辑、名额预留、在途排除全部不变。
  - **修改** `cleanup`：返回 `(files []archiveFile, sorted bool, rec *compressRecord)`——files 为清理幸存者（MaxBackups>0 时为已排序尾部，sorted=true；否则为 removeExpired 过滤后/原始快照，sorted=false），rec 为本轮入口在途快照（单快照纪律：补压必须消费与清理同一份 rec/now/元数据，禁止二次 Load/二次 stat/二次 readdir）。Go 语句式调用忽略返回值合法，**既有测试调用点零改动兼容**。
- 测试：既有 `TestCleanup*` 全族必须继续绿（行为不变证明）；T-C3-10（min 选择与 `sortByModTime` 首元素等价性，含同 ModTime/钳制场景）。
- 验证：`go test ./internal/rotator -run "TestCleanup|TestCompareArchive|TestMinSelection" -count=1`。

### 步骤 6：统一扫描收尾——剪枝、选择、补压、清零

- 落点：`internal/rotator/rotator.go` `rotate` 步骤 9，**修改**触发条件并改调**新增**方法 `maintainArchives()`（落位 cleanup.go 或 rotator.go，建议 cleanup.go 与扫描逻辑同文件）：
  - 触发条件：`(r.cfg.MaxBackups > 0 || r.cfg.MaxAge > 0) || (r.cfg.Compress && r.pendingHint.Load())`。
  - `maintainArchives()`：调用 `cleanup()` 取 (files, sorted, rec)；`Compress=true` 时调用**新增** `compressBacklog(files, sorted, rec)`。Compress=false 时行为与现状逐位一致（仅多一次函数调用与返回值传递，0 alloc）。
- `compressBacklog` 语义（调用方持 mu，全部内存操作 + 至多一次 `compressAsync` 发起）：
  1. **剪枝**：账本 nil 短路。非 nil 时遍历账本键（≤失败数），对扫描幸存者线性比对 dir/name（零分配）；不在集合且非在途 src 的键删除。在途豁免：rec≠nil 时对 `rec.src` 做一次 Dir/Base 分解比对（每扫描 ≤1 次路径分解，仅失败态+在途时发生）。账本清空后可置回 nil（释放桶内存，可选）。
  2. **单遍选择 + pending 计数**：遍历 files 一次，逐候选判定候选资格 = 非 `.gz`（`strings.HasSuffix(name, gzSuffix)`）∧ **非 symlink（消费 `archiveFile.symlink` 标志，draft-2 B1/S15）** ∧ 非已放弃（账本复合键查询，零 Join）∧ 非延迟中（C1，M2 接入）。前提（按代码事实修正，draft-2 B1）：活跃文件/配置 symlink 槽位/在途 {src,gz} 对已由 `matchArchives` 排除；**归档形状 symlink 仍在扫描集合内（清理删除链接本身的既有行为不变，D3），须在候选资格判定中显式排除**。同时累计 pending 数并记录最旧合格者：
     - sorted=true：从头部顺序扫描，首个合格者即候选（复用 `evictExcess` 全序，零额外排序）。
     - sorted=false（MaxBackups=0）：以 `compareArchive` 做 O(N) min 选择（等价全序首元素）；C1 on 时改为一次 `sortByModTime` 原地排序同时取首（补压）/末（延迟排除）两端——M2 落实，M1 先按 C1 off 实现并留参数位。
     - 禁止新建切片/排序副本；禁止二次遍历（pending 计数与选择同遍）。
  3. **清零**：pending==0 → `r.pendingHint.Store(false)`。pending>0 保持置位直至排空。
  4. **发起**：候选存在 → `r.compressAsync(candidate.path())`（每扫描 ≤1；path() 的 1 次 Join 仅在真正发起时发生，与既有直压路径同量级瞬态成本）。CAS 失败由步骤 4 置位点 b 兜底，下轮再试。
  5. （M3 接入点）pending 数写入 `compressPending` 计数器（mu 下 int64，本步骤先留写入位）。
- 并发论证：账本读写两侧（rotate 持 mu / 失败 goroutine 短暂持 mu）均受 mu 保护，无竞争；pendingHint 为 atomic，goroutine 置位与 rotate 读/清零无锁安全。清零与置位的交错：置位发生在扫描判定之后的失败 → 下轮扫描再清，不丢事件（保守方向安全）。
- 测试：T-C3-1（收敛）、T-C3-2（扫描计数 ≤1/切分）、T-C3-8（健康态免扫描/积压触发双向断言）、T-C3-4（账本上界+剪枝+在途豁免白盒）、T-C3-9（三置位路径）、T-C3-10（min 等价性）、T-C3-11（symlink 候选排除，draft-2 B1/S15）。
- 验证：`go test ./internal/rotator -run "TestBacklog|TestUnifiedScan|TestPendingHint" -count=1`。

### 步骤 7：verbose 三格式钉住

- 落点：步骤 4 已实现；本步骤为测试钉住（规格 §4.5 表）：
  - `rotatelogs: compress busy, skipping <path>`（既有，不变）
  - `rotatelogs: compress retry <path> (attempt <n>/3): <err>`
  - `rotatelogs: compress give up <path> after 3 attempts: <err>`
- 断言：单行、前缀恰一次、仅 -v 门控（复用既有 execute/compress 测试的 stderr 捕获模式）。

### 步骤 8：Close 语义确认（零代码改动 + 测试钉住）

- `Close`（`internal/rotator/rotator.go`）不改动：closed 置位后 Write 拒绝 → 不再产生切分 → 不再发起补压；`compressWg.Wait` 等待在途。
- 测试：T-C3-6（Close 不发起新补压；待补压归档关停后保持未压缩；Close 等待在途完成）。
- 验证：`go test ./internal/rotator -run "TestClose" -count=1`。

## 2. 测试映射（规格 §8.3 + 审计新增；详见 [05-testing-and-gates.md](05-testing-and-gates.md)）

| 测试族 | 提案测试函数（新增文件 `internal/rotator/backlog_test.go`，比较器等价性入 `cleanup_test.go`） | 覆盖 | 平台 |
|---|---|---|---|
| T-C3-1 | TestBacklogConvergence | A1：高频切分 .gz 覆盖率收敛 100%（有界重试内） | Win+Unix |
| T-C3-2 | TestUnifiedScanCount | A2：readdir ≤1/切分；全关=0（扫描计数注入点，`matchArchives` 入口计数，测试白盒读取） | Win+Unix |
| T-C3-3 | TestCompressRetryLimit / TestCompressVerboseFormats | A3：恰 3 次放弃 + 三格式钉住 | Win+Unix |
| T-C3-4 | TestAttemptLedgerPruning | A4：剪枝/上界=扫描数/懒创建 nil/在途 src 豁免（白盒） | Win+Unix |
| T-C3-5 | TestBacklogRestartRecovery | A5：放弃后重启重新候选 | Win+Unix |
| T-C3-6 | TestCloseNoNewBacklog | A6：Close 边界 | Win+Unix |
| T-C3-7 | TestCompressDisabledRegression | Compress=false 与基线逐位一致 | Win+Unix |
| T-C3-8（审计新增） | TestPendingHintScanGating | 双向：健康态（首扫后）扫描=0；skip/失败后扫描触发且 ≤1/切分 | Win+Unix |
| T-C3-9（审计新增） | TestPendingHintSetPaths | 三置位路径各一：skip-if-busy / 失败注入（ioCopy）/ 重启遗留；清零仅在 pending=0 | Win+Unix |
| T-C3-10（审计新增） | TestMinSelectionEquivalence | O(N) min 与 sortByModTime[0] 逐位等价（同 ModTime/DA-2 钳制/name tie-break） | Win+Unix |
| T-C3-11（draft-2 B1/S15 新增） | TestBacklogSymlinkExclusion | 归档形状 symlink 不得成为补压候选：白盒构造 symlink=true 的 `archiveFile` 快照喂 `compressBacklog`，断言被排除且不计入 pending 误判——含"指向活跃文件"与"指向外部文件"两个子用例（白盒快照构造，无需真实 symlink/权限，双平台真绿禁 Skip）；既有清理测试（symlink 命中清理删链接本身）不回归；`matchArchivesFlat` 标志记录的真实文件系统正确性由既有 Unix 测试 `TestCleanupFlatSymlinkTargetMTime` 扩展断言钉住（仅加断言，不改既有语义） | Win+Unix |

失败注入纪律：真实文件系统 + `ioCopy` 式包级注入点（DESIGN §10.1/§12.3）；禁止 Unix 权限/句柄语义假设（禁止 chmod 0500 模拟不可写、禁止对 O_WRONLY 句柄 Truncate）；禁止 t.Skip（D5）。

## 3. 实现顺序建议与每步验证

| 序 | 内容 | 验证命令（每步必须绿后再进） |
|---|---|---|
| 1 | 步骤 1+2（常量+字段，无行为变化） | `go build ./...`；`go test ./internal/rotator -count=1`（既有全量不回归） |
| 2 | 步骤 5（比较器提取+cleanup 返回值，行为不变） | `go test ./internal/rotator -run "TestCleanup|TestMinSelection" -count=1` |
| 3 | 步骤 4（置位点 b/c + 记账 + verbose） | `go test ./internal/rotator -run "TestCompress" -count=1` |
| 4 | 步骤 3+6（首扫置位 + 触发 refine + 收尾） | `go test ./internal/rotator -run "TestBacklog|TestUnifiedScan|TestPendingHint|TestAttemptLedger" -count=1` |
| 5 | 步骤 7+8（格式/Close 钉住） | `go test ./internal/rotator -run "TestClose|TestCompressVerbose" -count=1` |
| 6 | 全量回归 + 基准 | `go test ./... -count=1`（Windows 本机按 [05](05-testing-and-gates.md) 隔离策略）；Unix：`go test ./internal/rotator -run '^$' -bench 'BenchmarkRotateBackpressure|BenchmarkCompressBackpressure' -benchmem -count=5` |
| 7 | 逃逸与红线 | `go build -gcflags='-m' ./internal/rotator`（账本/选择无意外逃逸）；Unix gate-1/gate-2 基线轮 |

## 4. 验收出口（M1 准出，对照 [06](06-milestones-and-rollout.md)）

- A1–A6 + T-C3 全族（含 8/9/10/11）双平台绿；Compress=false 回归逐位一致。
- [性能契约](01-performance-contract.md) G2 全部断言过：健康态 Δallocs=0/Δns≤5ns（draft-2 Q2/S17 精确化）、仅压缩无清理健康态扫描=0、账本健康态 nil、选择零排序副本、每切分 readdir ≤1、补压 ≤1/扫描。
- gate-1（16MB）/gate-2（零丢失）基线轮不回归；`BenchmarkCompressBackpressure` 证明补压与直压 B/op、allocs 一致。

（C3 分册完）