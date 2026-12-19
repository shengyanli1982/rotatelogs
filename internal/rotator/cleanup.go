package rotator

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// globReplacer 将 pattern 中的 §3.3 时间占位符逐 token 替换为通配符 *
// （D4：app-%Y-%m-%d.log → app-*-*-*.log，比 §4.3 示例 app-*.log 更严格，
// 避免误删字面量段数不同的同前缀文件）。
var globReplacer = newGlobReplacer()

func newGlobReplacer() *strings.Replacer {
	pairs := make([]string, 0, 2*len(strftimeReplacements))
	for token := range strftimeReplacements {
		pairs = append(pairs, token, "*")
	}
	return strings.NewReplacer(pairs...)
}

// archiveGlobs 返回 D4 匹配变体集：基础 glob、压缩产物 .gz、冲突序号 .[0-9]*。
// 序号变体的尾部 * 同时覆盖"序号+压缩"组合（如 app.log.1.gz），
// 否则压缩产物与序号文件永不清理导致磁盘泄漏。
func archiveGlobs(pattern string) []string {
	g := globReplacer.Replace(pattern)
	return []string{g, g + gzSuffix, g + seqSeparator + seqGlobSuffix}
}

// archiveBaseGlobs 返回 D4 变体集的基名形态（C1 平面目录快路径专用）：
// 目录部分为字面量时，全路径匹配退化为对固定目录内 entry 基名的匹配，
// 与 archiveGlobs 的 glob 语义逐变体等价（§3.3 token 不含路径分隔符，
// token 替换与取 Base 可交换；M5 已拒绝字面量中的 glob 元字符）。
func archiveBaseGlobs(pattern string) []string {
	g := globReplacer.Replace(filepath.Base(pattern))
	return []string{g, g + gzSuffix, g + seqSeparator + seqGlobSuffix}
}

// cachedBaseGlobs 返回基名变体集的实例缓存（性能优化循环 2，候选 2b）：
// 懒初始化恰好一次（nil 判定安全——archiveBaseGlobs 恒返回 3 元素非 nil
// 切片），此后 flat/walk 两生产路径逐轮复用。pattern 静态性前提见
// baseGlobs 字段 doc（cfg 值字段、New 后无再赋值）。冻结 oracle
// matchArchivesGlob 不消费本缓存（继续每轮 archiveGlobs 全路径变体，
// 冻结纪律——语义演进禁入）。
func (r *Rotator) cachedBaseGlobs() []string {
	if r.baseGlobs == nil {
		r.baseGlobs = archiveBaseGlobs(r.cfg.Pattern)
	}
	return r.baseGlobs
}

// patternDirHasMeta 报告 pattern 目录部分经 token 替换后是否含 glob 元字符
// （cronolog 形态：目录含 strftime 占位符，如 %Y/%m/）。M5 已在启动时拒绝
// 字面量中的元字符，故 meta 只可能来自 token 替换；该判定与"目录含时间
// 占位符"等价，且对未经验证的白盒配置保守——任何 meta 都走 Glob 回退路径。
func patternDirHasMeta(dir string) bool {
	return strings.ContainsAny(globReplacer.Replace(dir), globMetaChars)
}

// archiveKey 是压缩重试账本（compressAttempts）的复合键（C3，规格 §4.3，
// S11 实现级细化）：与归档全路径一一对应，语义等价于 map[string]int 的全
// 路径键，但选择侧查账本零字符串拼接分配（严格优于 H2 预算口径：失败态
// 记账 ≤1 次路径分解/失败，选择侧零 Join）。与 archiveFile 的 dir/name
// 同构：登记侧（noteCompressFailure）以 filepath.Dir/Base 分解构造；消费侧
// 由 archiveFile.ledgerKey 映射（快路径直取 dir/name 字段，回退路径对
// name=完整路径做零分配 Dir/Base 分解），两侧键空间恒一致。
type archiveKey struct {
	dir  string
	name string
}

// archiveFile 是一个 cleanup 候选，携带匹配阶段一次获取的 mtime 快照
// （已按 cleanup 入口 now 完成 DA-2 钳制），贯通 removeExpired 过期判定
// 与 sortByModTime 排序——消除旧实现对同一批文件的第 2/3 轮 os.Stat（C1，
// 2026-11-14 性能优化）。路径惰性构造：快路径只存基名+目录（扫描热循环
// 零路径拼接分配），仅在真正删除/告警时经 path() 拼接；回退路径 name 即
// 完整路径（dir 为空）。排序 tie-break 按 name 比较：快路径同目录内基名
// 序与完整路径序等价（公共前缀），回退路径 name 本就是完整路径，与旧实现
// strings.Compare(path) 逐位一致。
// symlink 标志（C3，draft-2 B1/S15）：扫描阶段在既有 ModeSymlink/statFollow
// 判定处顺带记录（禁止为判定新增第二次 stat，单快照纪律），仅供补压候选
// 资格判定消费——归档形状 symlink 禁止成为压缩/补压对象（规格 §3.1 不变量 1）；
// 清理语义不变：symlink 仍纳入清理候选、命中即删链接本身（D3）。
type archiveFile struct {
	dir     string    // 快路径：所属目录；回退路径：空
	name    string    // 快路径：基名；回退路径：完整路径
	mod     time.Time // DA-2 钳制后的 mtime
	clamped bool      // 是否发生钳制（tie-break：被钳制者优先删除）
	symlink bool      // 条目本身是否 symlink（lstat 视角，S15）
}

// ledgerKey 将扫描幸存者映射为重试账本复合键（C3，S11）：与 noteCompressFailure
// 的 Dir/Base 记账口径同构——快路径直取 dir/name 字段（dir 为 filepath.Dir
// 产物恒 clean，与 Dir(Join(dir,name)) 逐位一致）；回退路径（dir=""、name=
// 完整路径）对 name 做 Dir/Base 零分配分解（clean 路径的子串切分，无拼接）。
func (f *archiveFile) ledgerKey() archiveKey {
	if f.dir != "" {
		return archiveKey{dir: f.dir, name: f.name}
	}
	return archiveKey{dir: filepath.Dir(f.name), name: filepath.Base(f.name)}
}

// path 返回候选的完整路径（快路径惰性拼接，仅删除/告警时调用）。
func (a archiveFile) path() string {
	if a.dir == "" {
		return a.name
	}
	return filepath.Join(a.dir, a.name)
}

// cleanup 执行机会式清理（§4.3）：仅在切分事件后顺带执行，零定时器/常驻 goroutine。
// 先按 MaxAge 删除过期归档，再对剩余文件按修改时间（ModTime）升序删除超额的最旧
// 部分、保留最新 MaxBackups 个（两者同时生效取更严格）。2026-11-13 L5 修订：
// 排序键由文件名改为 ModTime——固定名+序号模式下字典序与时间序不一致
// （app.log.10 < app.log.2；序号重用后 app.log 携带新数据），按名字排序会误删
// 较新归档。任何失败仅 Verbose 警告，禁止传播进主写入流程（§4.8）。
//
// 在途压缩快照每轮只读取一次（P1-2）：排除判定与保留名额预留必须基于同一
// 视图，否则"matchArchives 已按在途排除、evictExcess 再读时记录已清空"的
// 交错会同时丢失排除项与名额，导致该轮一个不删、归档数突破 MaxBackups 上界。
// 当前时间同样在入口单次快照（DA-2）：钳制判定与 MaxAge cutoff 必须基于
// 同一 now，与在途排除的单快照纪律一致。文件元数据（mtime）自 C1 起也只在
// matchArchives 阶段获取一次并贯通后续判定——与上述单快照纪律对齐，同时
// 消除同一批文件的重复 stat 轮次。
// C3 起返回清理幸存者快照（files/sorted/rec 三元组，maintainArchives 消费）：
// files 为清理删除后的幸存归档（MaxBackups>0 时为 evictExcess 已原地排序的
// 保留尾部，sorted=true；否则为 removeExpired 过滤后/原始扫描快照，保序
// sorted=false），rec 为本轮入口的在途压缩快照。单快照纪律（规格 §4.2）：
// 补压必须消费与清理同一份 rec/now/元数据，禁止二次 Load/stat/readdir。
// 既有 Go 语句式调用点忽略返回值合法，零改动兼容。
func (r *Rotator) cleanup() (files []archiveFile, sorted bool, rec *compressRecord) {
	rec = r.compressing.Load()
	now := r.now()
	files = r.matchArchives(rec, now)
	if r.cfg.MaxAge > 0 {
		files = r.removeExpired(files, now)
	}
	if r.cfg.MaxBackups > 0 {
		files = r.evictExcess(files, rec != nil)
		sorted = true
	}
	return files, sorted, rec
}

// maintainArchives 是切分后的统一归档维护入口（C3，规格 §4.2/§4.4，rotate
// 步骤 9 调用，调用方持 mu）：单次扫描（cleanup）同时服务清理与补压——
// 清理先于补压（D3：禁止对即将被删除的归档发起压缩，不浪费 IO），补压消费
// 与清理同一份幸存者/排序态/在途快照（单快照纪律：禁止二次 Load/stat/
// readdir）。Compress=false 时与旧 cleanup 行为逐位一致（仅多一次布尔分支
// 与返回值传递，0 alloc）；清理未配置（MaxBackups=0 且 MaxAge=0）而
// Compress=true 时扫描照做、清理阶段天然跳过、补压照常（规格 §4.2）。
func (r *Rotator) maintainArchives() {
	files, sorted, rec := r.cleanup()
	if r.cfg.Compress {
		r.compressBacklog(files, sorted, rec)
	}
}

// compressBacklog 在清理幸存者中选择最旧的待补压归档并发起至多 1 个补压
// （C3，规格 §4.4；S4 FIFO 最旧优先、S12 单遍选择；调用方持 mu）。五步语义：
//
//	① 剪枝——账本 nil 短路；非 nil 时对扫描幸存者线性比对（ledgerKey，零
//	   分配），不在集合且非在途 src 的键删除（文件已被清理/已压缩成功/外部
//	   删除，§4.3）；在途豁免（R-LED）：rec.src 被 matchArchives 排除出扫描
//	   集合，其账本条目必须保留，否则重试计数复位=无界重试变体；
//	② 单遍选择 + pending 计数——候选资格 = 非 .gz ∧ 非 symlink（S15）∧
//	   非已放弃（账本复合键查询零 Join）∧ 非延迟中（C1/M2 已接入：
//	   CompressDelay=true 时排除扫描幸存者全序末元素，规格 §5.3/D2；
//	   sorted=false 且 C1 开启时改走一次原地 sortByModTime——首端补压/
//	   末端延迟排除一次排序两用，详见函数内注释）；sorted=true 头部顺序扫
//	   首个合格者（复用 evictExcess 全序，零额外排序）；sorted=false 且
//	   C1 关闭以 compareArchive 做 O(N) min（与全序首元素逐位等价，
//	   T-C3-10 钉住，M1 行为逐位不变）；禁止新建切片/排序副本/二次遍历
//	   （P2，选择 Δallocs=0）；
//	③ 清零——pending==0 且本轮扫描成功（scanFailed=false，P2-2：失败的
//	   扫描未确认任何事，跳过清零）且压缩 goroutine 退出窗口已闭合
//	   （compressBusy=false，P2-2 交错竞态：busy=true 蕴含 defer 链未走完、
//	   失败源仍被在途排除、pending 低估）→ pendingHint.Store(false)
//	   （唯一清零点，规格 §4.2）；
//	④ 发起——候选存在 → compressAsync(candidate.path())（每扫描 ≤1；path()
//	   的 1 次 Join 仅真正发起时发生；CAS 失败由置位点 b 兜底，下轮再试）；
//	⑤ pending 写入位（compressPending 计数器，M3 已接入，S7 快照语义：
//	   每扫描重算，两次扫描间不更新）。
//
// 并发：账本读写两侧均受 mu 保护；pendingHint 为 atomic。失败置位与本轮
// 清零的交错（P2-2，审计 §3.2）：置位方 noteCompressFailure 的
// hint.Store(true) 完成后，goroutine 还需走完 defer 链（dst.Close、
// src.Close 两个 syscall）才到 compressing.Store(nil)——"置位完成 ≠
// 在途记录清除"存在 µs 级结构窗口，此间持 mu 的扫描将失败源按在途
// 排除、pending 低估为 0，若仅凭 pending==0 清零即覆盖刚完成的置位、
// 丢失 C3 补偿事件（仅 --compress 无清理的门控下，失败源在下一个置位
// 事件到来前永不被扫描补偿）。修复：清零条件追加 !compressBusy.Load()
// ——busy 的 defer（compress.go:99）注册早于 compressing 的 defer（:100），
// LIFO 下晚执行，busy=false 蕴含 compressing 已清、失败源已入扫描集，
// 此时清零安全；busy=true 期间跳过清零为保守方向（hint 多保留一轮仅
// 多一次扫描，无副作用，下轮扫描再评估）。
// 同步分支锁上下文（P0-1）：步骤 ④ 发起的 compressAsync 若命中
// openCompressPair 失败，该分支为同步路径、就在本方法调用方持有的 mu
// 临界区内执行——记账经 noteFailureLedgerLocked（约定持 mu，不重复
// Lock）、§4.5 格式 warnf 锁内输出（与 rotate 步骤 7 既有模式一致），
// 无死锁；goroutine 侧失败出口（compressStream err / panic 兜底）不持
// mu，经 noteCompressFailure 完整封装（内部取锁）。
func (r *Rotator) compressBacklog(files []archiveFile, sorted bool, rec *compressRecord) {
	// ① 剪枝（健康态账本 nil 短路，0 alloc）
	if r.compressAttempts != nil {
		var srcKey archiveKey
		if rec != nil {
			// 在途豁免键：每扫描 ≤1 次路径分解（仅失败态+在途时发生）。
			srcKey = archiveKey{dir: filepath.Dir(rec.src), name: filepath.Base(rec.src)}
		}
		// D8（P3，性能优化循环 2）：幸存者键先一次 O(N) 建集合，账本剪枝
		// 从 O(K×N) 嵌套线性扫（每账本键全量扫幸存者切片且逐次调
		// ledgerKey，失败态 K≈N 时最坏 O(N²)）降为 O(K) 哈希查；集合
		// 成员判定与线性 contains 语义等价（行为逐位不变，
		// TestAttemptLedgerPruning 钉住）。分配仅失败态发生（健康态 nil
		// 短路在前，零成本路径不变）。
		alive := make(map[archiveKey]struct{}, len(files))
		for i := range files {
			alive[files[i].ledgerKey()] = struct{}{}
		}
		for k := range r.compressAttempts {
			if rec != nil && k == srcKey {
				continue // R-LED：在途 src 条目豁免剪枝
			}
			if _, ok := alive[k]; !ok {
				delete(r.compressAttempts, k)
			}
		}
	}
	// ② 单遍选择 + pending 计数（零副本、零额外排序、零 Join）
	//
	// C1 延迟排除（M2 接入，规格 §5.3/D2/S6/H5，在途跳过口径 (a)）：
	// CompressDelay=true 时延迟排除目标 = 本轮扫描幸存者**全序末元素**——
	// 与 cleanup 完全同源（同 compareArchive 全序、同 DA-2 钳制，禁止第二套
	// 时间口径）。取端零额外排序（H3/H5）：sorted=true（MaxBackups>0）直接
	// 复用 evictExcess 已排序幸存者尾部末元素；sorted=false 做**一次**
	// sortByModTime 原地排序（C1 开启时 M1 的 O(N) min 分支改走排序）——
	// 首端供补压选择、末端供延迟排除，一次排序两用，禁止两次排序/副本
	// （P2）；files 为 cleanup 局部所有切片（与 evictExcess 同款原地排序
	// 纪律），排序无别名逃逸。
	// 在途 src 跳过（口径 (a)，03 §1 步骤 5 二选一钉住）：matchArchives 已
	// 将在途 {src,gz} 对排除出扫描集合，延迟豁免只作用于**扫描集合**末元素
	// ——逻辑全序最新者为在途 src 时，本轮豁免落在次新未压缩归档上（该 src
	// 本就不可再压缩，豁免对其为空操作；完成压缩变 .gz 后下轮末元素自然
	// 前移），其余归档照常参与 FIFO，禁止误判"无候选"（T-C1-4 钉住）。
	// 末元素为 .gz 或已放弃时豁免为空操作（S6：禁止解压）——排除判定是
	// .gz/symlink/已放弃过滤之外的附加过滤，其余未压缩候选照常参与。
	// pending 口径：延迟中归档不计入 pending（候选集口径，规格 §6.3/§4.4），
	// pending==0 清零逻辑不变（M1，下方步骤 ③）。
	if r.cfg.CompressDelay && !sorted && len(files) > 1 {
		sortByModTime(files)
		sorted = true
	}
	delayIdx := -1
	if r.cfg.CompressDelay && len(files) > 0 {
		delayIdx = len(files) - 1
	}
	best := -1
	pending := 0
	for i := range files {
		if delayIdx >= 0 && files[i].dir == files[delayIdx].dir &&
			files[i].name == files[delayIdx].name {
			continue // C1：延迟中（全序最新）不入候选集、不计入 pending
		}
		if !r.backlogEligible(&files[i]) {
			continue
		}
		pending++
		if best < 0 || (!sorted && compareArchive(files[i], files[best]) < 0) {
			best = i // sorted=true：首个合格者即全序最旧；sorted=false：O(N) min
		}
	}
	// ③ 清零（唯一清零点：扫描确认 pending=0；P2-2——扫描失败时
	// scanFailed=true，失败扫描未确认任何事，跳过清零、hint 保留给
	// 下轮扫描补偿；P2-2 退出窗口门控——compressBusy=true 蕴含压缩
	// goroutine 的 defer 链未走完：compressing 未清、置位点 c 的失败源
	// 仍被在途排除，pending 低估不构成"已确认 0"，同样跳过清零。
	// 正确性依据：busy 的 defer（compress.go:99）注册早于 compressing
	// 的 defer（:100），LIFO 下晚执行——busy=false 蕴含 compressing 已
	// 清、失败源已入扫描集，此时清零安全；busy=true 期间跳过清零为
	// 保守方向：hint 多保留一轮仅多一次扫描，无副作用）
	if pending == 0 && !r.scanFailed && !r.compressBusy.Load() {
		r.pendingHint.Store(false)
	}
	// ⑤ pending 写入位（M3 接入，C4 compressPending 计数器，S7 快照语义）：
	// 每扫描重算、两次扫描间不更新——压缩完成事件携带上次扫描值，消费者
	// 按事件时间语义解读（规格 §6.3）。mu 下普通 int64 赋值（调用方持 mu，
	// 关闭态仍进行：纯内存写入不属行为差异，F6 口径）。
	r.compressPending = int64(pending)
	// ④ 发起（每扫描 ≤1，S4 FIFO 最旧优先）
	if best >= 0 {
		r.compressAsync(files[best].path())
	}
}

// backlogEligible 报告扫描幸存者是否具备补压候选资格（规格 §4.4 候选集
// 排除面）：非 .gz 形态 ∧ 非 symlink（S15：归档形状 symlink 禁止成为压缩
// 对象，消费扫描快照标志，与指向目标无关）∧ 非已放弃（账本累计达
// CompressMaxAttempts，本进程生命周期内禁止再发起；nil 账本读取零值安全）。
// 活跃文件/配置 symlink 槽位/在途 {src,gz} 对已由 matchArchives 排除出扫描
// 集合（前提，draft-2 B1 按代码事实修正）。C1 的"延迟中最新归档排除"
// （M2 已接入）由 compressBacklog 选择步骤 ② 的延迟排除目标判定承担
// （规格 §5.3，扫描幸存者全序末元素，位置性判定）——本函数不消费延迟
// 状态，资格面仅 .gz/symlink/已放弃三项，职责边界不变。
func (r *Rotator) backlogEligible(f *archiveFile) bool {
	if strings.HasSuffix(f.name, gzSuffix) {
		return false
	}
	if f.symlink {
		return false
	}
	if r.compressAttempts[f.ledgerKey()] >= CompressMaxAttempts {
		return false
	}
	return true
}

// clampModTime 执行 DA-2 时钟 step 回拨钳制（2026-11-13 审计修订）：
// mtime > now 的归档（时钟快进期产物——NTP step 校正/VM 挂起恢复后其
// mtime 落在未来）钳制为 now 参与排序与 MaxAge cutoff，返回钳制后时间与
// 是否发生钳制。不钳制则未来 mtime 归档恒冒充"最新"且恒不过期，回拨后
// 的清理会删除真实最新归档、保留陈旧归档（保留语义反转）。
func clampModTime(mod, now time.Time) (time.Time, bool) {
	if mod.After(now) {
		return now, true
	}
	return mod, false
}

// evictExcess 按 §4.3 保留修改时间最新的 MaxBackups 个归档、删除更旧者。
// 压缩在途的源文件不参与删除（matchArchives 已按同一快照排除，P1-2），但
// 占用一个保留名额：源→.gz 是等量交换且在途源恒为最新归档，占位后已完成
// 归档只保留 MaxBackups-1 个，压缩完成即收敛回 §14.1-5 的"最多 N 个"上界，
// 不放宽数量契约。inFlight 必须来自本轮 cleanup 的同一快照；mtime 的 DA-2
// 钳制已在 matchArchives 阶段按入口 now 快照完成，本函数不再触时钟。
// C3 起返回保留尾部（candidates[n:]，n≤0 时原样返回全序切片）：供补压候选
// 选择零额外排序复用（H3/S12—— survivors 已按 sortByModTime 全序原地排列，
// 补压取头部首个合格者）。删除逻辑、名额预留、在途排除全部不变。
func (r *Rotator) evictExcess(files []archiveFile, inFlight bool) []archiveFile {
	keep := r.cfg.MaxBackups
	if inFlight {
		keep--
	}
	candidates := sortByModTime(files)
	n := len(candidates) - keep
	if n > 0 {
		for _, f := range candidates[:n] {
			p := f.path()
			if err := os.Remove(p); err != nil {
				r.warnf("cleanup remove %s: %v", p, err)
			} else {
				r.pruneEmptyDirs(p)
			}
		}
	}
	if n <= 0 {
		return candidates
	}
	return candidates[n:]
}

// compareArchive 是归档全序比较器（C3 提取自 sortByModTime 内匿名比较器，
// 包级函数，行为逐位不变）：钳制后 ModTime 升序 → 同刻被钳制者在前（视为
// 更旧，真实当期新文件幸存）→ name 升序 tie-break（快路径=同目录基名序≡
// 完整路径序；回退路径=完整路径序，与旧实现一致，DA-2 确定性保持）。
// 补压候选的 O(N) min 选择（compressBacklog sorted=false 分支）必须复用本
// 比较器，与全序首元素逐位等价（S12，T-C3-10 钉住），禁止另立第二套时间口径。
func compareArchive(a, b archiveFile) int {
	if c := a.mod.Compare(b.mod); c != 0 {
		return c
	}
	if a.clamped != b.clamped {
		if a.clamped {
			return -1
		}
		return 1
	}
	return strings.Compare(a.name, b.name)
}

// sortByModTime 将 files 按修改时间升序原地排列（§4.3 排序键，全序定义见
// compareArchive）并返回：列表前端最旧，供 MaxBackups 从前向后删除超额、
// 尾部保留最新 N 个。mod 为 matchArchives 阶段的快照值（已按 DA-2 以
// cleanup 入口单一 now 快照钳制）。Stat/Lstat 失败的文件已在 matchArchives
// 阶段警告并排除出删除候选（无法确认时序的文件不删）；C1 起排序消费贯通
// 的元数据快照，不再对每个文件重复 os.Stat。原地排序：files 为 cleanup
// 局部所有，排序零额外分配。
func sortByModTime(files []archiveFile) []archiveFile {
	slices.SortFunc(files, compareArchive)
	return files
}

// removeExpired 删除修改时间早于 MaxAge 天前的归档，返回存活文件列表。
// cutoff 基于 cleanup 入口的单一 now 快照（DA-2）；未来 mtime 按钳制后
// 值（=now）参与判定——不因此提前过期（now > cutoff 恒成立属正确语义：
// 它们由 MaxBackups 淘汰或等真实时间追上后过期），也不再逃逸出候选计数。
// C1 起判定消费 matchArchives 阶段贯通的 mod 快照（与旧实现逐文件
// clampModTime(os.Stat) 的判定输入一致），不再追加第 3 轮 stat。
// 原地过滤（INFO-A，2026-11-15）：kept 复用 files 底层数组——files 为
// cleanup 局部所有（matchArchives 每轮新建），无别名逃逸；过滤保序，
// 后续 sortByModTime/evictExcess 消费语义不变，省去每轮 N×64B 拷贝分配。
func (r *Rotator) removeExpired(files []archiveFile, now time.Time) []archiveFile {
	cutoff := now.AddDate(0, 0, -r.cfg.MaxAge)
	kept := files[:0]
	for _, f := range files {
		if f.mod.Before(cutoff) {
			p := f.path()
			if err := os.Remove(p); err != nil {
				r.warnf("cleanup remove %s: %v", p, err)
			} else {
				r.pruneEmptyDirs(p)
			}
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

// matchArchives 按 D4 变体集匹配归档文件并去重（C1 双路径 → C-V2 三路径，
// 2026-11-14/16 性能优化），剔除：当前活跃文件 r.path、cfg.Symlink 本身
// （M4：绝对化比较，防止误删 symlink）、压缩在途的 {源文件, 精确 .gz 目标}
// 对（P1-2/NEW-P1-1：§4.2 步骤 8/9 同轮交错窗口；rec 为本轮 cleanup 入口
// 读取的在途快照，与 evictExcess 的名额预留共用同一视图）、目录与
// Stat/Lstat 失败项。路径选择：pattern 目录部分含 glob meta（cronolog
// 形态，归档跨日期目录分布）→ 走多目录单遍走树（matchArchivesWalk，
// C-V2，双平台——性能优化循环 1 起移除 Windows glob 回退，见
// splitWalkShapeWindows doc）；目录部分为字面量（生产主流平面目录形态，
// M5 保证字面量无 *?[）→ 单遍扫描快路径（matchArchivesFlat）。两条
// 生产路径与冻结的 glob oracle（matchArchivesGlob，等价性测试 oracle）
// 语义逐项一致（见各自 doc）。
func (r *Rotator) matchArchives(rec *compressRecord, now time.Time) []archiveFile {
	r.archiveScanCount++ // 白盒扫描计数（T-C3-2/T-C3-8，见字段声明 doc）
	r.scanFailed = false // 每扫描轮重置失败标记（P2-2；D1 起三路径失败出口置位）
	active := filepath.Clean(r.path)
	skipLink := r.symlinkAbs()
	dir := filepath.Dir(r.cfg.Pattern)
	if patternDirHasMeta(dir) {
		// 性能优化循环 1（2026-12-19，方案 A）：移除 2026-11-16 审查 P1
		// 方案 B 的 Windows glob 回退——splitWalkShape 已平台感知（
		// splitWalkShapeWindows），Windows cronolog 形态走单遍走树。
		// 基准（Windows amd64，Scan-N1000）：glob 回退 74.8ms/3728KB/
		// 37864 allocs → 走树后向平面路径 1.24ms 量级靠拢（数值见
		// 基准报告与 Task Result 对照表）。行为语义经
		// TestCleanupCronologWindowsWalkDispatch 等价性三角钉住。
		return r.matchArchivesWalk(active, skipLink, rec, now)
	}
	return r.matchArchivesFlat(dir, active, skipLink, rec, now)
}

// pathsEqual 报告两个已 Clean 的路径是否指向同一文件（D2，2026-12-19
// 审计）：NTFS/FAT/ReFS 大小写不敏感，而 Clean/Abs 与字符串相等均不做
// 大小写归一，Readdir/Glob 侧取文件系统记录的实际大小写——pattern/
// symlink/在途记录派生的比较基准与磁盘记录出现大小写漂移（跨进程
// pattern 写法不一致、外部工具改名）时"Windows 语义同一文件、字符串
// 不等"，排除判定漏判（活跃文件/symlink 槽位被周期删除、名额挤占多删
// 归档）。Unix 大小写敏感是正确语义，保持精确比较。分发形态同
// globMetaChars 先例（var+IIFE，不新增 build-tag 生产文件）。
var pathsEqual = func() func(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold
	}
	return func(a, b string) bool { return a == b }
}()

// candidateAccepted 报告候选 m 是否通过全部排除判定（活跃文件 / M4
// symlink 槽位 / P1-2 在途压缩对），回退路径使用；快路径以等价的名字级
// 预计算判定替代（见 matchArchivesFlat），避免逐候选拼接完整路径。
func (r *Rotator) candidateAccepted(m, active, skipLink string, rec *compressRecord) bool {
	if pathsEqual(filepath.Clean(m), active) {
		return false
	}
	if skipLink != "" {
		if abs, err := filepath.Abs(m); err == nil && pathsEqual(abs, skipLink) {
			return false
		}
	}
	if rec != nil && compressInFlight(filepath.Clean(m), rec) {
		return false
	}
	return true
}

// matchArchivesFlat 是平面目录快路径（C1，生产主流形态：pattern 目录部分
// 为字面量）：os.Open(dir) 一次 + File.Readdir(-1)（infos 模式，内部经
// fstatat(dirfd, basename) 以 lstat 语义逐条目取 FileInfo，零路径拼接）
// 替代 3×filepath.Glob 的 3 轮目录 open+readdir+close 与后续 2~3N 轮
// 独立 stat；D4 三个变体以 filepath.Match 在内存中匹配基名（fnmatch CPU
// 占比可忽略——profile 实测 0.4%）。syscall 总量从 3×(open+readdir+close)
// + 2~3N 降至 1×(open+readdir+close) + N×fstatat。
//
// 排除判定按名字级预计算（与 candidateAccepted 的全路径比较数学等价：
// entry 基名不含分隔符，Clean(Join(dir,name))≡Join(Clean(dir),name)，
// 相等判定可分解为目录段+基名段独立比较），扫描热循环零字符串分配；
// 完整路径仅对被删除/告警的少数文件惰性构造（archiveFile.path）。
// 与回退路径的两处已证等价差异：① infos 模式对目录内全部条目 lstat
// （含不匹配者；lstat 成本低，换取省掉 2 轮完整目录扫描）；② readdir
// 与 lstat 间隙消失的文件被 Readdir 静默跳过（旧路径为 warn+排除，
// 净效果一致：不删、不计数）。ReadDir 失败仅警告（§4.8）并按已读到的
// 部分继续——候选缺失方向是"少删"（安全侧）；open/Readdir 两失败出口
// 同时置 scanFailed（P2-2）：失败扫描的空/残集合不构成"pending=0 已
// 确认"，compressBacklog 的唯一清零点据此跳过 pendingHint 清零。
func (r *Rotator) matchArchivesFlat(dir, active, skipLink string, rec *compressRecord, now time.Time) []archiveFile {
	// 性能优化循环 2（候选 2b）：变体集实例缓存（懒初始化一次），
	// 消除每轮 archiveBaseGlobs 重算的 4 allocs。
	variants := r.cachedBaseGlobs()
	// 变体模式合法性预检一次（对齐回退路径 Glob 的坏模式告警语义；
	// M5 校验下生产不可达）。
	for _, v := range variants {
		if _, err := filepath.Match(v, ""); err != nil {
			r.warnf("cleanup match %s: %v", v, err)
		}
	}
	f, err := os.Open(dir)
	if err != nil {
		r.warnf("cleanup readdir %s: %v", dir, err)
		// P2-2：目录 open 失败 = 扫描整体失败，候选空集不构成
		// "pending=0 已确认"——置失败标记，compressBacklog 跳过清零。
		r.scanFailed = true
		return nil
	}
	// 刻意使用已弃用的 File.Readdir（infos 模式）而非 File.ReadDir：
	// 本路径需要**每个 entry 的完整 FileInfo**（mtime 判定），Readdir 内部
	// 经 fstatat(dirfd, basename) 直接取 lstat 结果（3 alloc/文件：name
	// 字符串+syscall 路径转换+fileStat）；ReadDir 返回 DirEntry，其 Info()
	// 需再拼接 parent+"/"+name 全路径后走 Lstat（实测 6 alloc/文件，
	// Scan-N1000 allocs 6040 vs 3030）。弃用告示面向"只需名字/类型"的
	// 常规场景，本场景恰是其例外；os.Root 无 ReadDir（go1.26），双句柄
	// 替代（Readdirnames+Root.Lstat）分配相同但每轮 cleanup 多付一对
	// open/close（darwin 实测 ~60-90µs）。Go 1 兼容性承诺保障该 API 不移除。
	infos, err := f.Readdir(-1)
	if cerr := f.Close(); cerr != nil {
		r.warnf("cleanup readdir close %s: %v", dir, cerr)
	}
	if err != nil {
		r.warnf("cleanup readdir %s: %v", dir, err)
		// P2-2：Readdir 失败（部分/全部条目未读到）同样属"扫描未确认"，
		// 与 open 失败出口一致置失败标记——清零判定跳过，候选缺失方向
		// 仍是"少删"（安全侧）。
		r.scanFailed = true
	}

	// 名字级排除基准预计算（等价性见函数 doc）。
	cleanDir := filepath.Clean(dir)
	activeBase := filepath.Base(active)
	activeHere := pathsEqual(filepath.Dir(active), cleanDir)
	var skipBase, skipDir string
	if skipLink != "" {
		skipBase = filepath.Base(skipLink)
		skipDir = filepath.Dir(skipLink)
		if absDir, aerr := filepath.Abs(dir); aerr != nil || !pathsEqual(absDir, skipDir) {
			// Abs 失败或目录不同：与旧实现"Abs(m)≠skipLink 不跳过"一致
			skipBase = ""
		}
	}
	var srcBase, gzBase string
	srcHere, gzHere := false, false
	if rec != nil {
		srcHere = pathsEqual(filepath.Dir(rec.src), cleanDir)
		srcBase = filepath.Base(rec.src)
		gzHere = pathsEqual(filepath.Dir(rec.gz), cleanDir)
		gzBase = filepath.Base(rec.gz)
	}

	// 性能优化循环 2（候选 2a）：候选切片复用上轮容量（scanBuf[:0] 惯
	// 用法）——稳态目录集合大小恒定，第二轮起 append 零分配；容量不足时
	// append 自然扩容并经尾部 r.scanBuf = files 记住新容量。生命周期单轮
	// 所有（见 scanBuf 字段 doc），早期失败出口（open/Readdir 失败）不
	// 触碰缓冲，保持上轮容量供下轮复用。
	files := r.scanBuf[:0]
	for _, fi := range infos {
		name := fi.Name()
		if !matchAnyBase(variants, name) {
			continue
		}
		// 目录排除：lstat 视角 IsDir（与旧路径 Lstat 后判 IsDir 一致）。
		// symlink 指向的目录不在此排除——lstat 视角它是链接，与旧路径
		// 行为一致地纳入候选（删除的是链接本身）。
		if fi.IsDir() {
			continue
		}
		if activeHere && pathsEqual(name, activeBase) {
			continue
		}
		if skipBase != "" && pathsEqual(name, skipBase) {
			continue
		}
		if rec != nil && ((srcHere && pathsEqual(name, srcBase)) || (gzHere && pathsEqual(name, gzBase))) {
			continue
		}
		mod := fi.ModTime()
		// S15：symlink 快照标志在既有 ModeSymlink 判定处顺带记录（零新增
		// stat，单快照纪律），供补压候选资格判定消费；清理语义不变。
		isLink := fi.Mode()&os.ModeSymlink != 0
		if isLink {
			// symlink：跟随目标取 mtime（与旧实现排序/过期阶段 os.Stat
			// 语义一致）；悬空 symlink Stat 失败 → 警告并排除，保全
			// "无法确认时序的文件不删"语义。
			st, ok := r.statFollow(filepath.Join(dir, name))
			if !ok {
				continue
			}
			mod = st.ModTime()
		}
		clampedMod, clamped := clampModTime(mod, now)
		files = append(files, archiveFile{dir: dir, name: name, mod: clampedMod, clamped: clamped, symlink: isLink})
	}
	// 候选 2a：记住本轮（可能扩容后的）切片，供下轮容量复用。
	r.scanBuf = files
	return files
}

// matchAnyBase 报告基名 name 是否命中任一 D4 基名变体。坏模式的 Match
// 错误已在 matchArchivesFlat 入口预检告警，此处按未命中处理。
func matchAnyBase(variants []string, name string) bool {
	for _, v := range variants {
		if ok, _ := filepath.Match(v, name); ok {
			return true
		}
	}
	return false
}

// statFollow 跟随 symlink 获取目标 FileInfo；失败（悬空链接等）仅警告，
// 调用方将候选排除出删除集。
func (r *Rotator) statFollow(m string) (os.FileInfo, bool) {
	fi, err := os.Stat(m)
	if err != nil {
		r.warnf("cleanup stat %s: %v", m, err)
		return nil, false
	}
	return fi, true
}

// walkMetaChars 是走树形状解析的段元字符集，与 filepath 内部 hasMeta 的
// Unix 集合 *?[\ 一致：\ 在 Match 中是转义符、属"元"字符——含 \ 的字面量
// 段必须与 Glob 一致地落入段模式（经 filepath.Match 转义语义匹配）而非
// 字面量前缀，否则该形态下双路径语义分叉。M5 已保证字面量段不含 *?[，
// 故该集合的实际来源为 token 替换派生的 * 与字面量残留的 \。
// 2026-11-17 审计 R5-P1：M5 禁集在 Unix 已补 \，"字面量残留的 \" 场景在
// Unix 生产不可达（启动即拒绝）；集合保留用于白盒保守判定，常量值不动。
const walkMetaChars = `*?[\`

// walkDir 是 matchArchivesWalk 显式栈的目录项：dir 为自 root 起逐段拼接的
// 完整路径（与 Glob 输出同构的排序键形态），depth 为已匹配的目录段数
// （depth == len(comps) 即叶层）。
type walkDir struct {
	dir   string
	depth int
}

// splitWalkShape 解析 pattern 的走树形状（C-V2）：root 为目录部分经 token
// 替换后首个含段元字符的路径段之前的字面量前缀（为空时相对路径用 "."、
// 绝对路径用 "/"——与 Glob 递归剥离至 meta-free 前缀后的 cleanGlobPath
// 底座一致），comps 为其后的全部目录段（token 段替换为 *、字面量段原样，
// 统一经 filepath.Match 匹配——与 Glob 逐层拆分的段模式逐位一致；M5
// 保证字面量段无 *?[，Unix 另禁 \，2026-11-17 审计 R5-P1）。token 不含
// 路径分隔符，故"整体替换再分段"与"逐段替换"等价（C1 已论证）。
// 平台分隔符感知（性能优化循环 1，matchArchivesGlob doc 登记的方案 A
// 实施，2026-12-19）：此前硬编码 Unix "/"——Windows 上 filepath.Dir 经
// Clean 归一恒返回 "\" 路径 → 零切分 → cronolog 形态分发永远落入 glob
// 回退（60× 扫描差距，见基准报告 2026-12-19-bench-coverage-pprof-
// baseline）。现按 GOOS 分流：Unix 保持 "/" 逐位不动；Windows 走
// splitWalkShapeWindows（volume/根相对/相对三形态）。
func splitWalkShape(pattern string) (root string, comps []string) {
	repl := globReplacer.Replace(filepath.Dir(pattern))
	if runtime.GOOS == "windows" {
		return splitWalkShapeWindows(repl)
	}
	abs := strings.HasPrefix(repl, "/")
	rest := repl
	if abs {
		rest = repl[1:]
	}
	segs := strings.Split(rest, "/")
	meta := 0
	for ; meta < len(segs); meta++ {
		if strings.ContainsAny(segs[meta], walkMetaChars) {
			break
		}
	}
	prefix, comps := segs[:meta], segs[meta:]
	switch {
	case len(prefix) == 0:
		if abs {
			root = "/"
		} else {
			root = "."
		}
	case abs:
		root = "/" + strings.Join(prefix, "/")
	default:
		root = strings.Join(prefix, "/")
	}
	return root, comps
}

// splitWalkShapeWindows 是 splitWalkShape 的 Windows 形态解析（方案 A，
// 性能优化循环 1）。输入 repl 为 token 替换后的 pattern 目录部分——
// filepath.Dir 内部经 Clean 归一，Windows 上恒为 "\" 分隔（原始 pattern
// 混用的 "/" 已被吸收，Windows 接受两种分隔符），且无连续/尾部分隔符。
// 三形态的 root 底座与 Glob 的 cleanGlobPath 一致：
//   - 盘符绝对（C:\logs\%Y）：volume "C:" 剥离后切分，root 重组
//     "C:\" + 字面量前缀；字面量前缀为空时退化为 "C:\"。
//   - UNC（\\srv\share\logs\%Y）：volume 为 \\srv\share，root 为其 +
//     "\" + 字面量前缀。
//   - 根相对（\logs\%Y，无 volume 前导 "\"）：root 保留前导 "\"（当前
//     盘根语义，open/Glob 同语义解析），空前缀退化为 "\"。
//   - 相对（logs\%Y）：字面量前缀原样、空前缀退化 "."（对齐 Glob
//     cleanGlobPath("")→"." 特例）。盘相对（C:logs，volume 后无分隔符）
//     罕见形态按原样拼接保留 drive-relative 语义（open 与 Glob 解析
//     一致，不做归一变换）。
//
// walkMetaChars 含 "\"：Windows 切分后段内不可能残留 "\"（分隔符已
// 剥离、Dir 已 Clean），该字符在判定域上恒不命中——集合保持常量不动
// （与 matchArchivesGlob doc 预估的平台化方案等效，但零新增分支）。
func splitWalkShapeWindows(repl string) (root string, comps []string) {
	vol := filepath.VolumeName(repl)
	rest := repl[len(vol):]
	rooted := strings.HasPrefix(rest, `\`)
	if rooted {
		rest = rest[1:]
	}
	segs := strings.Split(rest, `\`)
	meta := 0
	for ; meta < len(segs); meta++ {
		if strings.ContainsAny(segs[meta], walkMetaChars) {
			break
		}
	}
	prefix, comps := segs[:meta], segs[meta:]
	switch {
	case len(prefix) == 0:
		switch {
		case rooted && vol != "":
			root = vol + `\`
		case rooted:
			root = `\`
		case vol != "":
			root = vol
		default:
			root = "."
		}
	case rooted:
		root = vol + `\` + strings.Join(prefix, `\`)
	case vol != "":
		root = vol + strings.Join(prefix, `\`)
	default:
		root = strings.Join(prefix, `\`)
	}
	return root, comps
}

// matchComponent 报告中间层目录段候选 name 是否命中段模式 comp（token
// 替换后的 glob 形态；\ 保留 Match 转义语义——与 Glob 逐层 Match 一致）。
// 坏模式的 Match 错误已在 matchArchivesWalk 入口预检告警，此处按未命中
// 处理（matchAnyBase 同款容错）。
func matchComponent(comp, name string) bool {
	ok, _ := filepath.Match(comp, name)
	return ok
}

// matchArchivesWalk 是 cronolog 形态（pattern 目录部分含 strftime 占位符，
// 归档跨日期目录分布）的多目录单遍生产路径（C-V2，2026-11-16 性能优化；
// 双平台——性能优化循环 1 起移除 Windows glob 回退，形状解析见
// splitWalkShapeWindows）：显式栈 DFS 一次覆盖整棵日期树——每目录恰好
// 一次 open+Readdir(-1)+close，机械复用 matchArchivesFlat 已投产的选型
// （fstatat(dirfd, basename) lstat 语义 FileInfo，3 alloc/条目），替代
// 3×filepath.Glob 的 3 轮全树遍历、每轮前置的 os.Stat 存在性轮与逐候选
// Lstat。叶层对每个条目做 D4 三变体基名匹配（matchAnyBase），一次走树
// 同时收割全部变体（重复命中天然去重：每条目至多入栈一次，无 glob 路径
// seen map 的必要）。
//
// 语义输出与 matchArchivesGlob 逐位等价（等价性测试以其为冻结 oracle）：
//   - 中间层：段模式匹配后按 IsDir 下降（lstat 视角）；symlink 段经
//     statFollow 跟随判 IsDir——对齐 Glob 前置 os.Stat(dir) 的走查行为，
//     指向目录则下降其内容、悬空/指向文件则不下降（Glob 侧为静默跳过，
//     本路径差异仅为告警）。悬空中间层 symlink 会经 statFollow 告警。
//   - 叶层：变体匹配 + IsDir 排除后，经 candidateAccepted 全路径比较
//     （active / M4 symlink 槽位 / P1-2 在途压缩对，与 glob 路径逐位一致）；
//     archiveFile.name 为完整路径（dir 为空），排序键形态与 glob 输出一致。
//   - 每目录 open/Readdir 失败 warnf + 置 scanFailed（D1，P2-2 三路径
//     收编：集合不完整 = pending 未确认，compressBacklog 跳过清零），
//     open 失败 continue、部分读取按已有条目继续（§4.8 少删安全侧，
//     对齐 flat 路径）；Close 失败仅警告（不影响读取完整性）。readdir 与
//     fstatat 间隙消失的条目被 Readdir 静默跳过（净效果与旧路径一致：
//     不删、不计数）。
//   - 显式栈无递归深度上限——Glob 的 pathSeparatorsLimit（CVE-2022-30632
//     防护）是递归实现的防护细节而非行为契约（M5/M6 启动闸门已限 pattern
//     形态），pattern 目录层级深度即本路径的实际上限。
//
// 单快照纪律：仅消费 matchArchives 入参（now/rec 各一），不新增
// r.now()/compressing.Load() 调用（P1-2/DA-2）；clampModTime 以入口 now
// 贯通，DA-2 钳制与 tie-break 语义同 glob 路径。
func (r *Rotator) matchArchivesWalk(active, skipLink string, rec *compressRecord, now time.Time) []archiveFile {
	// 性能优化循环 2（候选 2a/2b，与 flat 路径同款）：变体集实例缓存 +
	// 候选切片复用上轮容量（原 var files 渐进扩容 ~2×log₂N 次分配 →
	// 稳态零分配）。
	variants := r.cachedBaseGlobs()
	root, comps := splitWalkShape(r.cfg.Pattern)
	// 变体/目录段模式合法性预检一次（对齐 flat 序言与 Glob ErrBadPattern
	// 的"警告+跳过"语义；M5/M6 校验下生产不可达）。
	for _, v := range variants {
		if _, err := filepath.Match(v, ""); err != nil {
			r.warnf("cleanup match %s: %v", v, err)
		}
	}
	for _, c := range comps {
		if _, err := filepath.Match(c, ""); err != nil {
			r.warnf("cleanup match %s: %v", c, err)
		}
	}
	leaf := len(comps)
	stack := []walkDir{{dir: root}}
	files := r.scanBuf[:0]
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		f, err := os.Open(it.dir)
		if err != nil {
			r.warnf("cleanup readdir %s: %v", it.dir, err)
			// D1（P2-2 三路径收编）：目录 open 失败 = 扫描集合不完整
			//（对齐 flat 路径出口），置失败标记防 pendingHint 误清零。
			r.scanFailed = true
			continue
		}
		infos, rerr := f.Readdir(-1)
		if cerr := f.Close(); cerr != nil {
			r.warnf("cleanup readdir close %s: %v", it.dir, cerr)
		}
		if rerr != nil {
			r.warnf("cleanup readdir %s: %v", it.dir, rerr)
			// D1（P2-2 三路径收编）：Readdir 失败（部分/全部条目未读到）
			// 同属"扫描未确认"，与 flat 路径出口一致置位。
			r.scanFailed = true
		}
		for _, fi := range infos {
			name := fi.Name()
			if it.depth == leaf {
				// 叶层：归档候选判定（目录与变体同形者排除，两判定
				// 均为纯谓词，序不影响结果集）。
				if !matchAnyBase(variants, name) || fi.IsDir() {
					continue
				}
				path := filepath.Join(it.dir, name)
				if !r.candidateAccepted(path, active, skipLink, rec) {
					continue
				}
				mod := fi.ModTime()
				// S15：symlink 标志在既有判定处顺带记录（与 flat 路径同
				// 口径，零新增 stat）；walk/glob 双侧同步记录以维持
				// C-V2 等价性（等价性测试逐字段对比）。
				isLink := fi.Mode()&os.ModeSymlink != 0
				if isLink {
					// symlink：跟随目标取 mtime（与 glob 路径 Lstat→
					// statFollow 语义一致）；悬空 → 警告并排除。
					st, ok := r.statFollow(path)
					if !ok {
						continue
					}
					mod = st.ModTime()
				}
				clampedMod, clamped := clampModTime(mod, now)
				files = append(files, archiveFile{name: path, mod: clampedMod, clamped: clamped, symlink: isLink})
			} else if matchComponent(comps[it.depth], name) {
				// 中间层：目录段候选。
				if fi.Mode()&os.ModeSymlink != 0 {
					// symlink 段：跟随 Stat 判 IsDir（对齐 glob 前置
					// os.Stat 走查）；悬空/指向文件不下降。
					child := filepath.Join(it.dir, name)
					if st, ok := r.statFollow(child); ok && st.IsDir() {
						stack = append(stack, walkDir{dir: child, depth: it.depth + 1})
					}
				} else if fi.IsDir() {
					stack = append(stack, walkDir{dir: filepath.Join(it.dir, name), depth: it.depth + 1})
				}
			}
		}
	}
	// 候选 2a：记住本轮（可能扩容后的）切片，供下轮容量复用。
	r.scanBuf = files
	return files
}

// matchArchivesGlob 是跨目录 glob 路径的原始实现（C-V2 之前的生产路径）：
// 3×filepath.Glob（D4 三变体，每轮全树遍历 + 每目录前置 os.Stat 存在性轮）
// + seen 去重 + 逐候选 Lstat + 目录排除。冻结 oracle（2026-11-16 审查 P1
// 方案 B 起确立，2026-12-19 性能优化循环 1 起 Windows 生产角色移除——
// matchArchives 分发双平台走 matchArchivesWalk）：
//   - 双平台等价性测试 oracle：TestCleanupCronologWalkGlobEquivalence
//     （Unix，含 symlink 形态）与 TestCleanupCronologWindowsWalkDispatch
//     （双平台，无 symlink 精简形态）的 oracle——本函数**语义冻结**保留，
//     勿随生产代码演进，两侧任何漂移都会被等价性断言捕获。
//   - 历史：方案 B（2026-11-16）期间兼任 Windows cronolog 生产路径
//     （splitWalkShape 硬编码 Unix "/"，Windows "\" 路径零切分导致
//     cronolog 清理静默失效，保守回退本函数）；方案 A（根治：
//     splitWalkShapeWindows 平台感知分段）已于性能优化循环 1 实施，
//     本函数回归纯 oracle 角色。冻结纪律不变：任何改动仍须过等价性
//     测试。
//
// D1（P2-2 三路径收编，2026-12-19 审计）：ErrBadPattern 出口与静默空集
// 探测（见函数尾部）置 scanFailed——候选集合输出（等价性断言面）不变，
// 仅失败标记语义随 Flat/Walk 路径同步收编（三路径统一"扫描未确认"语义）。
//
// C1 增量为元数据贯通：symlink 在本阶段即走 os.Stat 获取跟随后的
// FileInfo（悬空 symlink Stat 失败 → 警告并排除）。净效果与旧实现一致——
// 旧实现中悬空 symlink 通过 Lstat 进入候选后，才在 removeExpired/
// sortByModTime 的 Stat 阶段失败排除（同样警告、同样不删、同样不计数）；
// 非 symlink 文件 Lstat≡Stat，快照值与旧实现排序/过期阶段所取一致。
func (r *Rotator) matchArchivesGlob(active, skipLink string, rec *compressRecord, now time.Time) []archiveFile {
	seen := make(map[string]struct{})
	var files []archiveFile
	for _, g := range archiveGlobs(r.cfg.Pattern) {
		matches, err := filepath.Glob(g)
		if err != nil {
			r.warnf("cleanup glob %s: %v", g, err)
			// D1（P2-2 三路径收编）：Glob 错误 = 该变体扫描集合不完整，
			// 置失败标记防 pendingHint 误清零（对齐 flat/walk 路径）。
			r.scanFailed = true
			continue
		}
		for _, m := range matches {
			if _, dup := seen[m]; dup {
				continue
			}
			seen[m] = struct{}{}
			if !r.candidateAccepted(m, active, skipLink, rec) {
				continue
			}
			st, err := os.Lstat(m)
			if err != nil {
				r.warnf("cleanup lstat %s: %v", m, err)
				continue
			}
			if st.IsDir() {
				continue
			}
			fi := st
			// S15：symlink 标志在既有 Lstat 模式判定处顺带记录（零新增
			// stat）；本函数为冻结 oracle + Windows cronolog 生产路径，
			// 标志记录与 walk 侧同步演进以维持等价性测试逐字段一致。
			isLink := st.Mode()&os.ModeSymlink != 0
			if isLink {
				var ok bool
				if fi, ok = r.statFollow(m); !ok {
					continue
				}
			}
			mod, clamped := clampModTime(fi.ModTime(), now)
			files = append(files, archiveFile{name: m, mod: mod, clamped: clamped, symlink: isLink})
		}
	}
	// D1（P2-2 三路径收编，2026-12-19 审计）：Glob 对不可达目录静默返回
	// 空结果 + nil error（内部 os.Stat/open 失败被吞掉），空集假象与"扫描
	// 确认无归档"不可区分——空集形态对静态字面量前缀（staticDirPrefix）
	// 做一次 Stat 探测，失败（不存在/不可达）即置 scanFailed（compressBacklog
	// 跳过清零）；前缀可达的正常空集（首日安装/活跃文件独占）不受影响。
	// 前缀为空（相对 pattern 无字面量段，root="." 形态）时无可探测锚点，
	// 跳过（CWD 恒存在）。静态前缀是活跃文件目录的祖先（rotate MkdirAll
	// 保证），生产链路下前缀不可达 = 目录被外部重组/删除。
	if len(files) == 0 {
		if prefix := staticDirPrefix(filepath.Dir(r.cfg.Pattern)); prefix != "" {
			if _, serr := os.Stat(prefix); serr != nil {
				r.warnf("cleanup stat %s: %v", prefix, serr)
				r.scanFailed = true
			}
		}
	}
	return files
}

// staticDirPrefix 返回 dir 的最长静态字面量前缀（N3-B 空目录回收边界）：
// 截断至首个含 '%' 的路径段之前。字面量 '%'（非占位符，如 "100%/"）同样
// 视作截断点——受保护前缀因此收缩（回收尝试范围略放大），安全性由
// os.Remove 空目录语义 + ENOTEMPTY + 切分时 MkdirAll 自愈兜底；M5 已拒绝
// 字面量含 glob 元字符，占位符段与 '%' 判定等价。dir 无占位符（平面形态）
// 时原样返回。
func staticDirPrefix(dir string) string {
	last := 0 // 最近一个路径分隔符位置（前缀截断点）
	for i := 0; i < len(dir); i++ {
		if dir[i] == filepath.Separator || dir[i] == '/' {
			last = i
		} else if dir[i] == '%' {
			return dir[:last]
		}
	}
	return dir
}

// pruneEmptyDirs 对已删除归档 f 的父目录链做 best-effort 向上回收（N3-B，
// 2026-11-15 审计：cronolog 形态空日期目录永不回收 → inode 随年龄线性累积、
// 每轮 Glob 须 readdir 全部历史空目录）。os.Remove 仅删空目录：活跃文件/
// 第三方文件/存活归档所在目录 ENOTEMPTY 即停；不越过 pattern 的静态字面量
// 目录前缀（前缀本身及其祖先绝不删除）。平面形态父目录即字面量前缀，循环
// 天然不执行。失败静默——ENOTEMPTY/ENOENT 是预期的终止语义而非异常（§4.8）。
func (r *Rotator) pruneEmptyDirs(f string) {
	boundary := staticDirPrefix(filepath.Dir(r.cfg.Pattern))
	for d := filepath.Dir(f); d != boundary; d = filepath.Dir(d) {
		if p := filepath.Dir(d); p == d {
			return // 已到根/当前目录：边界及其祖先绝不删除
		}
		if err := os.Remove(d); err != nil {
			return
		}
	}
}

// compressInFlight 报告 m 是否为在途压缩的源文件或其精确 .gz 目标产物
// （P1-2/NEW-P1-1）：排除集精确为 {rec.src, rec.gz} 两元素——gz 名由
// createGzFile 定名后随记录同步发布，半成品产物恒被覆盖。禁止按 ".N.gz"
// 名字家族猜测豁免：家族排除会连带保护已完成的历史归档（src.gz/src.N.gz），
// 固定名+压缩+MaxBackups 模式下可淘汰集永远追不上序号探测的家族增长，
// cleanup 空转、归档无界增长（§14.1-5）。历史 .gz 属正常归档，参与淘汰；
// 纯序号归档（如 src.1，非 gz）同样正常参与清理。
func compressInFlight(m string, rec *compressRecord) bool {
	return pathsEqual(m, rec.src) || pathsEqual(m, rec.gz)
}

// symlinkAbs 返回 cfg.Symlink 的绝对路径（M4 比较基准）。
// 未配置 Symlink 或解析失败时返回空串（不参与跳过判定）。
func (r *Rotator) symlinkAbs() string {
	if r.cfg.Symlink == "" {
		return ""
	}
	abs, err := filepath.Abs(r.cfg.Symlink)
	if err != nil {
		r.warnf("cleanup resolve symlink %s: %v", r.cfg.Symlink, err)
		return ""
	}
	return abs
}
