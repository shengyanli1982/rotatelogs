// Package rotator 实现按时间/大小/信号驱动的日志轮转写入器（io.WriteCloser）：
// strftime 文件名生成（§3.3）、冲突序号追加（§4.2）、机会式清理（§4.3）、
// 异步 gzip 压缩（§4.4）与 symlink 维护（§4.5）。
//
// 并发契约（2026-11-16 心跳 idle flush 变更，DESIGN §4.1 addendum）：
// Write/Close/Flush 由 mu 保护，可并发调用。并发参与者：心跳 flusher
// goroutine（mu 下触碰 buf，law 式双时钟 idle flush）、异步压缩 goroutine
// （compressWg/compressBusy/compressing 同步，不触碰写入路径数据结构）与
// 写入 RotateFlag 的 SIGHUP 信号 goroutine（atomic）。写入生产者仍为单一
// （cmd 层 pump 读 stdin）：内核管道缓冲已是阶段 1 解耦层，不引入 law 的
// MPSC/BufferPool（单生产者下冗余，且异步队列洪峰下无界增长 → OOM），
// 只借其心跳 idle flush 策略；mu 仅防低频 flusher 竞争，开销可忽略。
package rotator

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 文件与目录创建权限（实现选型，DESIGN 未记载、非契约值）：filePerm 0644
// 是日志文件与其 .gz 产物的创建权限（New/uniqueName/createGzFile 三处
// O_CREATE 共用，跨 rotator.go 与 compress.go 必须一致）；dirPerm 0755 是
// MkdirAll 自动创建父目录的权限（New 与 rotate 共用）。
const (
	filePerm = 0644
	dirPerm  = 0755
)

// Rotator 实现 io.WriteCloser，管理日志文件的写入和轮转。
// 并发安全性：Write/Close/Flush 由 mu 保护，可并发调用（2026-11-16 心跳
// idle flush 变更，见包 doc 与 DESIGN §4.1 addendum）。
// Rotate 可以从信号处理 goroutine 通过 atomic flag 间接触发。
type Rotator struct {
	cfg Config
	// mu 保护 buf/file/size/path/closed/nextRotate/lastByteNL、flush 双时钟、
	// compressAttempts 重试账本（C3）、scanFailed 扫描失败标记（P2-2）、
	// rotationErr 降级标记（D4）与 C4 mu 侧计数器（bytesWritten/rotations/
	// compressPending）及 statsEventPending 事件标记。
	// Write 全程持锁（rotate 在持锁下调用，内部用 flushLocked，禁止重复加锁）；
	// 心跳 flusher 每 FlushHeartbeatInterval 短暂持锁。单生产者 + 低频 flusher，
	// 锁竞争可忽略；mutex 不分配，Write 保持 0-alloc（r3 防回归基线）。
	mu           sync.Mutex
	path         string        // 当前活跃文件路径（D5，供 symlink/cleanup/compress 消费）
	file         *os.File      // 当前活跃文件
	buf          *writeBuffer // 自管理 64KB 写缓冲（P2-3 方案 B：瞬态 flush 失败数据保留、每次 Flush 真实重试自愈；语义详见 writebuffer.go）
	size         int64         // 当前文件已写入字节数
	lastByteNL   bool          // 当前文件最后写入字节是否为 '\n'（ByteAlign 行边界对齐判定，D1 修订 2026-12-04）
	nextRotate   time.Time     // 下一个时间切分点；RotationTime > 24h 时兼作周期递推锚点（DA-1）
	executeAt    time.Time     // 静默时钟：最后写入活动时间（Write 刷新，law 式）
	lastFlushAt  time.Time     // 饥饿上界时钟：最后成功 flush 时间（连续写入不得无限推迟 flush）
	RotateFlag   atomic.Bool   // SIGHUP 设置的强制切分标志（导出，供 cmd 层信号处理写入）
	compressBusy atomic.Bool   // 压缩并发标记（D5，skip-if-busy，ST-03 使用）
	// pendingHint 是压缩积压提示标志（C3，规格 §4.2 H1/S10）。置位方含不持
	// mu 的异步压缩 goroutine，必须 atomic。三置位点 = (a) New 启动首扫
	// （Compress=true，保 D2 重启恢复）；(b) compressAsync skip-if-busy CAS
	// 失败分支；(c) 压缩失败全部出口（noteCompressFailure，含 openCompressPair
	// 失败/compressStream err/panic 兜底）。唯一清零点 = 统一扫描确认待补压
	// pending=0（compressBacklog）。门控 rotate 步骤 9 的扫描触发：仅
	// --compress 无清理的健康态零新增扫描（G2 预算，启动首扫除外）。
	pendingHint atomic.Bool
	// compressing 记录压缩在途的源文件与其精确 .gz 目标名（nil = 无在途压缩）。
	// compressAsync 在 CAS 成功、产物定名（createGzFile）后、goroutine 启动前
	// 同步发布不可变 *compressRecord（NEW-P1-1），goroutine 退出时清空；
	// cleanup 经单快照消费，精确排除 {src, gz} 两元素并预留一个保留名额，
	// 消除 §4.2 步骤 8（压缩）与步骤 9（清理）的同轮交错窗口（P1-2）。
	compressing atomic.Pointer[compressRecord]
	compressWg  sync.WaitGroup
	// compressAttempts 是压缩重试账本（C3，规格 §4.3 H2/S11）：归档复合键
	// archiveKey → 累计失败次数。mu 保护（写方 = 失败压缩 goroutine 的
	// noteCompressFailure 与持 mu 的扫描剪枝，读方 = 持 mu 的补压候选判定）。
	// 懒创建（P3）：健康态保持 nil 直至首次压缩失败；每次统一扫描按幸存者
	// 集合剪枝（在途 src 豁免，R-LED），条目上界 = 本轮扫描归档数；进程内存
	// 态、禁止持久化（P10/D2，重启清空即已放弃归档自然恢复候选）。
	compressAttempts map[archiveKey]int
	// C4 统计计数器（规格 §6.3/§6.6，分册 04 §1 分工表为规范性，H6）：
	// bytesWritten/rotations/compressPending 为 mu 保护普通 int64——读写两侧
	// 均在 mu 内（Write/rotate/compressBacklog 持锁累计，快照锁内值拷贝），
	// 禁止改 atomic（Write 内 LOCK XADD 白付 5–20ns，P1/G1）；
	// compressSuccess/compressFailed 由不持 mu 的压缩 goroutine 更新，必须
	// atomic.Int64（禁止改 mu 保护，拉长临界区）。全部为值字段（禁指针/
	// 接口实参，V6 逃逸实证）；进程生命周期累计、重启归零、禁止持久化
	// （P10/D2）；常驻内存合计 ≪1KB（G5）。关闭态（StatsFile==""）计数
	// 累计仍进行——mu 下纯内存写入不属外部行为差异（规格 §6.1 F6 口径，
	// 三零断言面 = 0 分配/0 goroutine/0 外部行为差异）。
	bytesWritten    int64 // Write 成功接受的累计字节数（r.size 每切分归零，禁止复用为进程累计）
	rotations       int64 // 完成的切分次数（rotate 成功尾部 +1）
	compressPending int64 // 最近一次统一扫描的待补压归档数（S7 快照语义：每扫描重算，两次扫描间不更新）
	compressSuccess atomic.Int64
	compressFailed  atomic.Int64
	// statsBusy 是 C4 快照写单并发标记（skip-if-busy CAS，G4：在途写
	// goroutine ≤1、常驻 0、禁止 channel/队列排队结构 P4——高频事件丢弃
	// 不堆积，最新快照胜出，规格 §6.4/§6.5）。statsWg 供 Close 等待在途
	// 快照写；注册协议（规范性，R-CLOSE 防护）：statsWg.Add(1) 必须在持
	// mu 段内完成、先于解锁——Close 先置 closed（需获取 mu）再 Wait，任何
	// 已通过 closed 检查的 Write 必在解锁前完成 Add，Wait 不可能先于注册
	// 返回；CAS 失败方锁外立即配对 Done()。禁止改用 statsWg.Go（其内部
	// Add 发生在 spawn 时点，无法保证先于 Close 的 Wait）。
	statsBusy atomic.Bool
	statsWg   sync.WaitGroup
	// statsEventPending 是 C4 锁内事件标记（S16 时序：锁内标记、Write 解锁
	// 后派发、晚于 rotate 步骤 10 verbose）。mu 保护；仅事件点（rotate 尾部
	// / compressAsync 的 openCompressPair 失败分支——两者均在 Write 持锁段
	// 内执行）在 StatsFile!="" 时置位，关闭态零写入（G3 三零）；Write 解锁前
	// 消费一次并清零，一次 Write 内多事件合并为一份快照（最新值胜出，
	// 规格 §6.4 允许丢弃中间快照）。
	statsEventPending bool
	// scanFailed 标记最近一次统一归档扫描是否以失败告终（P2-2，2026-12-19
	// 审查修复；D1 三路径收编）：三路径失败出口统一置位——Flat 的
	// open/Readdir 失败、Walk 的目录 open/Readdir 失败（D1）、Glob 的
	// ErrBadPattern 与静默空集探测（D1，静态前缀不可达）。compressBacklog
	// 的唯一清零点消费——扫描失败时跳过 pendingHint 清零（规格 §4.2
	// 清零点="扫描**确认** pending=0"；失败扫描的空集假象若误清，仅
	// --compress 无清理的门控下积压归档在下一个置位事件前永不被扫描
	// 补偿）。每轮 matchArchives 入口重置；mu 保护（置位与消费均在
	// rotate 持锁链路内，测试直调同包串行）。
	scanFailed bool
	// archiveScanCount 是 matchArchives 入口的白盒扫描计数（T-C3-2/T-C3-8
	// 验收载体，规格 §4.2 R2"扫描计数注入点"）：钉住"每切分 readdir ≤1、
	// 仅 --compress 无清理健康态零新增扫描（启动首扫除外）、三者全关零
	// 扫描"。生产调用方持 mu（rotate 链路），测试同包串行（全仓零
	// t.Parallel），普通 int 零分配零逃逸；增量仅在扫描真实发生时执行，
	// 健康态零成本。D7（2026-12-19 审计）：包级共享计数器迁移为实例
	// 字段，消除多 Rotator 实例（测试/多句柄）共享互扰。
	archiveScanCount int
	// baseGlobs 是 D4 基名变体集（archiveBaseGlobs 产物）的懒初始化缓存
	//（性能优化循环 2，候选 2b）：pattern 纯静态派生——cfg 为值字段且
	// New 后无再赋值（pattern 在 Rotator 生命周期内不变），首次扫描构建
	// 一次、此后逐轮复用（消除每轮 Replace+切片+2 拼接共 4 allocs，
	// pprof alloc_objects 7.2% 热点）。mu 保护（读写均在 rotate 持锁
	// 链路 / 同包串行测试，同 archiveScanCount 纪律）。
	baseGlobs []string
	// scanBuf 是 matchArchives 候选切片的容量复用缓冲（性能优化循环 2，
	// 候选 2a）：扫描每轮新建 N×64B 候选切片（pprof alloc_space 24.9%
	// 热点，cleanup.go matchArchivesFlat make），稳态目录集合大小恒定——
	// 自上轮容量复用（scanBuf[:0] 起步）后 append 不再分配。生命周期单轮
	// 所有：产出的切片经 removeExpired/evictExcess 原地消费、
	// compressBacklog 同步消费，跨轮无持有者（白盒直调对比测试须先
	// Clone 快照，见 TestCleanupCronologWindowsWalkDispatch 适配注释）。
	// mu 保护（同上）。
	scanBuf []archiveFile
	// rotationErr 记录 rotate 步骤 2（关闭旧句柄）之后的首次失败根因
	// （D4，2026-12-19 审计）：此后旧句柄已关、buf 仍指向它且不会再有
	// 新文件——切分不可恢复，进程降级直至 Close。置位后 rotate 入口短路
	// 返回它（后续 Write 持续报真实根因，而非对已关句柄二次 Close 的
	// "file already closed"）；Close 以它为最高优先级返回并跳过对已关
	// 句柄的终刷/二次 Close。mu 保护（置位与消费均在持 mu 链路内）。
	rotationErr error
	closed      bool
	// flusher 生命周期：stopCh 由 Close 经 stopOnce 关闭（幂等，防重复 close
	// panic）；flusherWg 同步等待 flusher 退出。stopFlusher 不得持 mu——flusher
	// 可能正在等 mu，持 mu 等待会死锁（Close 生命周期步骤 b）。
	stopCh    chan struct{}
	flusherWg sync.WaitGroup
	stopOnce  sync.Once
}

// New 创建 Rotator 并打开初始日志文件。
// 第一步执行 cfg.Validate()（单一校验闸门，Addendum 2 §3.3），随后做依赖
// 时间计算的 M3a 检查；两者失败均返回 ErrInvalidConfig 包装且先于任何
// 文件操作。初始文件无法创建时返回运行期 error。
// 初始文件以追加方式打开（D3），保证进程重启幂等，不会重启即产生 .1 文件。
func New(cfg Config) (*Rotator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	r := &Rotator{cfg: cfg}
	name := r.formatName(r.now())
	if err := checkSymlinkDistinct(cfg.Symlink, name); err != nil {
		return nil, err
	}
	// M9a（C4，规格 §6.1）：stats 路径与日志/symlink 槽位防护——在
	// checkSymlinkDistinct 之后、任何文件操作之前（与 M3a 同闸门位置）。
	if err := checkStatsFileDistinct(cfg.StatsFile, name, cfg.Symlink); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(name), dirPerm); err != nil {
		return nil, fmt.Errorf(MsgPrefix+"mkdir %s: %w", filepath.Dir(name), err)
	}
	// ByteAlign 需要 ReadAt 读既有文件末字节初始化行边界状态，而 O_WRONLY
	// 句柄上 ReadAt 必失败（EBADF），故 ON 且 MaxSize>0 时以 O_RDWR 打开
	// （O_APPEND 追加语义不变）；OFF 或 MaxSize=0 时保持原 O_WRONLY——
	// MaxSize=0 时行对齐无消费方（needRotate size 条件被 MaxSize>0 短路），
	// ByteAlign 为纯 no-op，不对既有文件引入读权限要求（FA-4A，2026-12-04
	// ERC Round 1）；零值路径的打开方式与失败模式与现行行为逐字节等价。
	openMode := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if cfg.ByteAlign && cfg.MaxSize > 0 {
		openMode = os.O_CREATE | os.O_APPEND | os.O_RDWR
	}
	f, err := os.OpenFile(name, openMode, filePerm)
	if err != nil {
		return nil, fmt.Errorf(MsgPrefix+"open %s: %w", name, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf(MsgPrefix+"stat %s: %w", name, err)
	}

	r.file = f
	r.path = name
	// 自管理写缓冲（P2-3 方案 B，2026-12-19）：固定 64KB、无 sticky error，
	// 瞬态 flush 失败后数据保留、Flush 真实重试（取代 bufio.NewWriterSize）。
	r.buf = &writeBuffer{w: f, b: make([]byte, WriteBufferSize)}
	r.size = st.Size()
	// ByteAlign 行边界初始化（D1 修订，2026-12-04，DESIGN §4.1）：空文件/
	// 新建文件视为行首（true）；追加打开非空既有文件时经 f.ReadAt 读末字节
	// 恢复上一进程的行边界状态（跨进程行完整性，D3 联动）。ByteAlign=false
	// 或 MaxSize=0 时该字段无消费方，跳过读取——MaxSize=0 下 ByteAlign 为
	// 纯 no-op，保持 O_WRONLY 打开不变（FA-4A，2026-12-04 ERC Round 1）。
	r.lastByteNL = true
	if cfg.ByteAlign && cfg.MaxSize > 0 && st.Size() > 0 {
		var tail [1]byte
		if _, err := f.ReadAt(tail[:], st.Size()-1); err != nil {
			f.Close()
			return nil, fmt.Errorf(MsgPrefix+"read %s: %w", name, err)
		}
		r.lastByteNL = tail[0] == '\n'
	}
	r.nextRotate = r.boundaryAfter(r.now())
	// 双时钟初始化：启动时缓冲为空（Buffered()==0 守卫兜底），时钟置为当前
	// 时间，避免零值时间使首次心跳的差值恒超阈值。
	r.executeAt, r.lastFlushAt = r.now(), r.now()
	// C3 置位点 a（规格 §4.2 H1/S10）：Compress=true 时置位启动首扫提示——
	// 首次切分的统一扫描覆盖上一进程遗留的未压缩归档（D2 重启恢复，账本
	// 重启为空、已放弃归档自然重新候选）。New 内禁止任何扫描（启动零新增
	// IO）；Compress=false 零成本不置位。
	if cfg.Compress {
		r.pendingHint.Store(true)
	}
	// §4.5: 启动时创建/更新 symlink 指向当前文件；失败仅 verbose 警告，
	// 禁止阻断启动（§4.8）。Windows 降级提示经 symlinkPlatformNote 输出一次。
	if cfg.Symlink != "" {
		if cfg.Verbose && symlinkPlatformNote != "" {
			fmt.Fprintln(os.Stderr, symlinkPlatformNote)
		}
		if err := updateSymlink(r.path, cfg.Symlink); err != nil {
			r.warnf("symlink %s -> %s: %v", cfg.Symlink, r.path, err)
		}
	}
	// 心跳 flusher 仅在成功路径末尾启动（上方错误路径全部提前 return，
	// 不启动 goroutine，防泄漏）。
	r.stopCh = make(chan struct{})
	r.flusherWg.Add(1)
	go r.flushLoop()
	return r, nil
}

// Write 实现 io.Writer。写入前检查切分条件（时间/大小/RotateFlag，§4.2 OR 逻辑）。
// 单次 Write 跨越 MaxSize 边界时按边界分片（D1）：写满当前文件 → rotate → 继续写
// 剩余部分（可跨多个文件），保证每文件 ≤ MaxSize 且字节内容与顺序不变。
// ByteAlign=true 时 D1 改为行边界对齐（2026-12-04 修订，DESIGN §4.1）：跨界
// 分片推迟到剩余容量后的首个行尾（MaxSize 成为软上限，文件可超限到当前行
// 结尾）；未找到 '\n' 时整体写入、轮转推迟——单行长于 MaxSize 永不被切断。
// 字节内容与顺序保证不变；时间/SIGHUP 触发语义不变。
// 全程持 mu（与 Close/Flush/心跳 flusher 并发安全）；rotate 在持锁下调用。
//
// C4 显式分段（T-M3-3 重构，分册 04 §2 步骤 4）：mu.Lock → writeLocked
// （原主体整体搬移，逻辑逐行不变）→ 锁内事件判定（需要时 ≤80B 快照值拷贝 +
// statsWg.Add(1)——注册协议：Add 必须在持 mu 段内完成、先于解锁，杜绝
// Close.Wait 先于注册的竞态，R-CLOSE）→ mu.Unlock → 锁外 dispatchStats。
// 错误路径同经统一解锁段；禁止 defer 与显式解锁混用（双解锁风险）。
// statsEventPending 仅 StatsFile!="" 时由事件点置位——关闭态本段为单分支
// 短路（0 分配/0 goroutine/0 行为差异，G3 三零）。
func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	written, err := r.writeLocked(p)
	var snap statsSnapshot
	dispatch := false
	if r.statsEventPending {
		r.statsEventPending = false
		snap = r.statsSnapshotLocked()
		r.statsWg.Add(1)
		dispatch = true
	}
	r.mu.Unlock()
	if dispatch {
		// go 语句（闭包构造+快照逃逸 ~1–2 allocs）必须位于解锁之后（P5）。
		r.dispatchStats(snap)
	}
	return written, err
}

// writeLocked 是 Write 的原主体（C4 T-M3-3 显式分段重构：逻辑逐行不变，
// 调用方持 mu，"Locked" 后缀纪律同 flushLocked/maybeFlushIdleLocked）。
func (r *Rotator) writeLocked(p []byte) (int, error) {
	if r.closed {
		return 0, errClosed
	}
	// 静默时钟：每次 Write 刷新最后写入活动（law 式）。mutex/time.Now 均不
	// 分配，Write 保持 0-alloc（r3 防回归基线）。
	r.executeAt = r.now()

	written := 0
	for len(p) > 0 {
		if r.needRotate() {
			if err := r.rotate(); err != nil {
				return written, err
			}
		}
		chunk := p
		if r.cfg.MaxSize > 0 && r.size+int64(len(p)) > r.cfg.MaxSize {
			if r.cfg.ByteAlign {
				// D1 修订（行边界对齐）：切分点推迟到剩余容量 room 之后的
				// 首个 '\n'（含该字节，允许超限到行尾）。room 钳制 0：size
				// 已超限（上一分片行尾对齐所致）时从 p 行首找起。未命中
				// '\n' 时 chunk 保持 p 整体写入，轮转推迟到后续写入到达
				// 行尾（bytes.IndexByte 无分配，0-alloc 基线保持）。
				// int 收窄安全：本分支前置条件 size+len(p) > MaxSize 蕴含
				// room < len(p)，恒在 int 值域内。
				room := int(max(r.cfg.MaxSize-r.size, 0))
				if idx := bytes.IndexByte(p[room:], '\n'); idx >= 0 {
					chunk = p[:room+idx+1]
				}
			} else {
				// D1: 只写满当前文件剩余容量，下一轮循环经 needRotate 切分后续写。
				chunk = p[:r.cfg.MaxSize-r.size]
			}
		}
		n, err := r.buf.Write(chunk)
		r.size += int64(n)
		// C4 计数（规格 §6.3，G1 预算）：bytesWritten 为进程累计口径（r.size
		// 每切分归零，禁止复用）；mu 下一次普通整数加法（~1–2ns [估计]、
		// 0 alloc），Write 非切分路径禁止任何 atomic RMW/syscall/分配/字符串
		// 操作（P1）——本行是 C4 在 Write 热路径的唯一增量。
		r.bytesWritten += int64(n)
		written += n
		p = p[n:]
		if err != nil {
			return written, fmt.Errorf(MsgPrefix+"write %s: %w", r.path, err)
		}
		// 行边界跟踪（ByteAlign，D1 修订）：记录本分片是否停在行尾，供
		// needRotate 的 size 条件消费。成功路径 n == len(chunk) > 0。
		if r.cfg.ByteAlign {
			r.lastByteNL = chunk[n-1] == '\n'
		}
	}
	return written, nil
}

// Close 实现 io.Closer。flush 缓冲区、关闭文件、best-effort 刷新 symlink、
// 等待压缩完成。Close 幂等：重复调用返回 nil。
// 生命周期严格顺序（防死锁，DESIGN §4.1 addendum）：a. 锁内置 closed（并发
// Write 立即 errClosed）→ b. stopFlusher（不持 mu）→ c. 锁内终刷 + 关文件
// → d. symlink best-effort + compressWg.Wait + 错误合并。
func (r *Rotator) Close() error {
	// a. 早置 closed：并发 Write 在锁内立即看到 errClosed，不再触碰缓冲。
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()

	// b. 停心跳 flusher：此步不得持 mu——flusher 可能正阻塞在 mu.Lock，
	// 持 mu 等待会死锁。flusher 见 stopCh 退出，退出时不持 mu。白盒构造的
	// Rotator（未经 New）stopCh==nil、无 flusher，跳过。
	if r.stopCh != nil {
		r.stopOnce.Do(func() { close(r.stopCh) })
		r.flusherWg.Wait()
	}

	// c. 终刷 + 关文件（锁内；flushLocked 不重复加锁）。D4 降级态
	// （rotationErr != nil）：旧句柄已在 rotate 步骤 2 关闭、buf 自步骤 1
	// flush 后无新写入（Write 在降级后 fail-fast），跳过终刷/二次 Close，
	// 真实根因经尾部 switch 优先返回——避免误导性的 "file already
	// closed" 淹没首次失败原因。
	r.mu.Lock()
	var flushErr, closeErr, rotErr error
	if r.rotationErr != nil {
		rotErr = r.rotationErr
	} else {
		flushErr = r.flushLocked()
		closeErr = r.file.Close()
	}
	r.mu.Unlock()
	// §4.7 关停序列步骤 3：best-effort 更新 symlink——最后一次更新因瞬态
	// 失败残留错误指向时，这里是自愈机会；失败仅 verbose 警告，
	// 不影响 Close 返回值（§4.5 symlink 失败可容忍）。
	if r.cfg.Symlink != "" {
		if err := updateSymlink(r.path, r.cfg.Symlink); err != nil {
			r.warnf("symlink %s -> %s: %v", r.cfg.Symlink, r.path, err)
		}
	}
	// §6.1: 等待异步压缩 goroutine 完成后再返回，保证 Close 后 .gz 产物完整。
	r.compressWg.Wait()
	// C4（规格 §6.5 第 4 条，T-M3-5）：压缩侧收敛后追加等待在途快照写——
	// 压缩完成事件的 statsWg.Add(1) 发生在压缩 goroutine 退出（compressWg
	// Done）之前（注册协议），故 compressWg.Wait 返回时全部压缩侧注册已
	// 完成，本 Wait 覆盖全部在途快照写（顺序依据 draft-3 F4：必须先
	// compressWg 后 statsWg）。仅 StatsFile!="" 时执行——禁用态 Close 行为
	// 与现状逐字节一致（G3 三零）。等待不改变退出码（快照写失败本就仅
	// verbose）；Close 不追加终态快照事件（§6.2：在途压缩的终态已由压缩
	// 完成事件覆盖）。
	if r.cfg.StatsFile != "" {
		r.statsWg.Wait()
	}

	switch {
	case rotErr != nil:
		// D4 降级态：rotate 首次失败根因已含 MsgPrefix（rotate 构造），
		// 原样返回，closeErr/flushErr 均被跳过（上方 c 步骤）。
		return rotErr
	case flushErr != nil && closeErr != nil:
		// 双失败合并为单行：errors.Join 以 \n 连接会产生两行 stderr，
		// 违反"恰一行"输出契约（裁定 4）；多 %w 保持两条错误链均可
		// errors.Is 穿透。
		return fmt.Errorf(MsgPrefix+"flush %s: %w (close: %w)", r.path, flushErr, closeErr)
	case flushErr != nil:
		return fmt.Errorf(MsgPrefix+"flush %s: %w", r.path, flushErr)
	case closeErr != nil:
		return fmt.Errorf(MsgPrefix+"close %s: %w", r.path, closeErr)
	default:
		return nil
	}
}

// flushLocked 将缓冲刷入文件，成功后刷新 lastFlushAt（饥饿上界时钟）。
// 假定调用方持 mu；供 rotate 步骤 1、Close 终刷、心跳与 Flush 复用。
// 失败不更新时钟（law 同款）；writeBuffer 无 sticky error，数据保留在
// b[:n]，下一次 Flush 真实重试底层 write（P2-3 方案 B 自愈）。
func (r *Rotator) flushLocked() error {
	if err := r.buf.Flush(); err != nil {
		return err
	}
	r.lastFlushAt = r.now()
	return nil
}

// maybeFlushIdleLocked 执行 law 式双时钟 idle 判定（假定调用方持 mu）：
// 缓冲非空且（静默期已到 OR flush 被饥饿）→ flush。executeAt 管最后写入
// 活动（静默期），lastFlushAt 管最后成功 flush（连续写入不得无限推迟 flush，
// 饥饿上界 = FlushIdleTimeout）。成功后双时钟重置为 now；失败不更新时钟。
// 空缓冲（Buffered()==0）no-op：不 flush、不重置时钟。
func (r *Rotator) maybeFlushIdleLocked(now time.Time) error {
	if r.buf.Buffered() == 0 {
		return nil
	}
	if now.Sub(r.executeAt) < FlushIdleTimeout && now.Sub(r.lastFlushAt) < FlushIdleTimeout {
		return nil
	}
	if err := r.flushLocked(); err != nil {
		return err
	}
	r.executeAt, r.lastFlushAt = now, now
	return nil
}

// Flush 立即将缓冲数据刷入文件（导出，mu 保护，与 Write/Close 并发安全）。
// 时间驱动可见性由心跳 flusher 承担（上界 FlushIdleTimeout）；本方法供需要
// 显式 flush 点的调用方使用。
func (r *Rotator) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.flushLocked(); err != nil {
		return fmt.Errorf(MsgPrefix+"flush %s: %w", r.path, err)
	}
	return nil
}

// flushLoop 是心跳 flusher 主循环（New 成功路径末尾启动，law 式心跳策略）：
// 每 FlushHeartbeatInterval 醒来一次，在 mu 下做双时钟 idle 判定。flush 失败
// 仅 verbose 警告并继续循环——禁止在 flusher 里 crash；失败不更新时钟。
// P2-3 方案 B（2026-12-19 落地）：writeBuffer 无 sticky error，瞬态 flush
// 失败（磁盘满/NFS 瞬断）后数据保留在缓冲、失败不推进时钟，下次心跳以
// 原时钟条件重试底层 write——故障恢复后滞留数据完整落盘（自愈闭环，
// 取代方案 A 登记的"不可自愈、需重启"限制，见 README 已知限制）。
func (r *Rotator) flushLoop() {
	defer r.flusherWg.Done()
	ticker := time.NewTicker(FlushHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.mu.Lock()
			if !r.closed {
				if err := r.maybeFlushIdleLocked(r.now()); err != nil {
					r.warnf("idle flush %s: %v", r.path, err)
				}
			}
			r.mu.Unlock()
		}
	}
}

// warnf 在 Verbose 模式下输出附属操作（清理/压缩/symlink）的降级警告到 stderr。
// §4.8：此类失败仅警告、继续运行，禁止影响主写入流程。
func (r *Rotator) warnf(format string, args ...any) {
	if r.cfg.Verbose {
		fmt.Fprintf(os.Stderr, MsgPrefix+format+"\n", args...)
	}
}

// needRotate 报告任一触发条件是否满足（§4.2 OR 逻辑）。
// ByteAlign=true 时 size 条件收紧为"达到 MaxSize 且最后写入字节为 '\n'"
// （D1 修订 2026-12-04：行边界对齐，MaxSize 为软上限，轮转推迟到行尾）；
// ByteAlign=false（零值）时该附加项恒真，条件与旧行为逐字节等价。
// 时间/SIGHUP 条件语义不变。
func (r *Rotator) needRotate() bool {
	if r.cfg.RotationTime > 0 && !r.now().Before(r.nextRotate) {
		return true
	}
	if r.cfg.MaxSize > 0 && r.size >= r.cfg.MaxSize && (!r.cfg.ByteAlign || r.lastByteNL) {
		return true
	}
	return r.RotateFlag.Load()
}

// rotate 执行切分：关闭旧文件、打开新文件、触发清理和压缩。
// 私有方法，由 Write 内部在条件满足时调用（调用方须持 mu，本方法不加锁）。
// 严格按 §4.2 步骤 1-10 顺序执行；
// 步骤 7-9（symlink/compress/cleanup）为附属操作，失败仅 verbose 警告，
// 禁止传播进 Write 返回值（§4.8）。
func (r *Rotator) rotate() error {
	// 消费 SIGHUP 标志：CAS(true,false) 严格对应"触发本次切分的标志"；
	// rotate 执行窗口内到达的 HUP 得以保留给下一次 Write（尾部无条件
	// Store(false) 会将其吞掉，窗口语义不严格）。
	r.RotateFlag.CompareAndSwap(true, false)
	// D4 降级短路：步骤 2 之后的失败不可恢复（旧句柄已关、新文件未建），
	// 后续 rotate 尝试直接返回首次根因，避免二次 Close 的误导性
	// "file already closed"。
	if r.rotationErr != nil {
		return r.rotationErr
	}
	// 步骤 1: Flush writeBuffer 到文件（持锁下调用 flushLocked，不重复加锁；
	// 成功刷新 lastFlushAt——切分也是一次成功 flush 事件）。失败（含瞬态）
	// 即中止切分返回错误：writeBuffer 保留滞留数据，下一次 Write 的 rotate
	// 重入本步骤真实重试（P2-3 方案 B，取代 bufio sticky 永久阻断语义）。
	if err := r.flushLocked(); err != nil {
		return fmt.Errorf(MsgPrefix+"flush %s: %w", r.path, err)
	}
	oldPath := r.path
	// 步骤 2: 关闭当前文件句柄。
	if err := r.file.Close(); err != nil {
		err = fmt.Errorf(MsgPrefix+"close %s: %w", oldPath, err)
		// D4：Close 自身失败（句柄状态不确定，步骤 3 起未执行）同样
		// 不可恢复——切分未完成且无新文件，记降级态（见字段注释），
		// 补齐步骤 2 出口的状态机覆盖；后续 Write 与 Close 均以真实
		// 根因报告，而非每轮对句柄重试 Close 的重复误导错误。
		r.rotationErr = err
		return err
	}
	// 步骤 3: 基于当前时间 + pattern 生成新文件名。
	name := r.formatName(r.now())
	// 步骤 5 先于步骤 4/6 执行：时间格式化目录（如 /%Y/%m/）跨期时是新路径，
	// O_EXCL 冲突探测要求父目录已存在。
	if err := os.MkdirAll(filepath.Dir(name), dirPerm); err != nil {
		err = fmt.Errorf(MsgPrefix+"mkdir %s: %w", filepath.Dir(name), err)
		// D4：步骤 2 已关旧句柄，记降级态（见字段注释），Close 与后续
		// Write 均以真实根因报告。
		r.rotationErr = err
		return err
	}
	// 步骤 4 + 6: 冲突追加序号探测并创建新文件，writeBuffer 改指新文件。
	f, err := uniqueName(name)
	if err != nil {
		// D4：同上，步骤 2 后失败记降级态。
		r.rotationErr = err
		return err
	}
	r.file = f
	// 步骤 6（C3，2026-11-14 性能优化）：复用既有 writeBuffer 缓冲——步骤 1
	// 已 Flush 成功（缓冲必空，Reset 前提成立），Reset 改指新文件并复用 b
	// 底层数组（零再分配，消除每次 rotate 的 64KB 分配+清零/页错误），与
	// New 首建同容量等价。缓冲尺寸不变（WriteBufferSize 契约值，New() 首建
	// make 分配；白盒构造的 Rotator 须自带非 nil buf 方可 Reset）。
	r.buf.Reset(f)
	r.path = f.Name()
	r.size = 0
	r.nextRotate = r.boundaryAfter(r.now())
	// 步骤 7: 更新 symlink 指向新活跃文件（§4.5）；失败（含 M3b 拒绝替换
	// 真实文件）仅 verbose 警告，禁止传播进 Write。
	if r.cfg.Symlink != "" {
		if err := updateSymlink(r.path, r.cfg.Symlink); err != nil {
			r.warnf("symlink %s -> %s: %v", r.cfg.Symlink, r.path, err)
		}
	}
	// 步骤 8: 异步压缩已关闭的旧文件（§4.4 skip-if-busy），失败仅 verbose 警告。
	// C1（规格 §5.2，H4）：CompressDelay=true 时抑制直压——刚切分文件即
	// 统一扫描全序最新归档，必须保持未压缩（供 tail -f / 旧式采集器跨轮转
	// 读取）；压缩仅经补压路径发起（该文件在下一轮切分产生更新归档后经
	// compressBacklog 候选选择自然降级为待补压，无降级动作代码）。删调用
	// 为负成本：省一次 CAS+双 open+spawn+gzip 整套瞬态开销，此处仅多一个
	// 布尔分支（计入 G2 Δns≤5ns 预算；C1 off 行为与 M1 定型逐位一致）。
	if r.cfg.Compress && !r.cfg.CompressDelay {
		r.compressAsync(oldPath)
	}
	// 步骤 9: 机会式清理旧归档（§4.3 MaxAge/MaxBackups）与压缩积压补偿
	// （C3，规格 §4.2）。触发条件 refine（S10）：(MaxBackups>0 ∨ MaxAge>0) ∨
	// (Compress ∧ pendingHint)——承诺"仅 --compress 无清理"的健康态零新增
	// 扫描（启动首扫除外）；三者全关零扫描不变。统一扫描同时服务清理与
	// 补压（清理先于补压，D3），失败仅 verbose 警告。
	if r.cfg.MaxBackups > 0 || r.cfg.MaxAge > 0 || (r.cfg.Compress && r.pendingHint.Load()) {
		r.maintainArchives()
	}
	// C4 计数（规格 §6.3）：rotate 成功尾部 +1（mu 下普通 int64，本行以下
	// 全部错误路径已提前 return，计数恰对应"完成的切分"）。
	r.rotations++
	// 步骤 10: verbose 模式输出切分事件到 stderr。
	if r.cfg.Verbose {
		fmt.Fprintf(os.Stderr, MsgPrefix+"rotated %s -> %s\n", oldPath, r.path)
	}
	// C4 切分事件标记（规格 §6.2，S16：锁内标记、Write 解锁后派发，晚于
	// 步骤 10 verbose）。仅 StatsFile!="" 时置位——关闭态零写入（G3）。
	if r.cfg.StatsFile != "" {
		r.statsEventPending = true
	}
	return nil
}

// uniqueName 以 O_CREATE|O_EXCL 原子创建日志文件，文件名冲突时按 §4.2 步骤 4
// 追加序号（.1, .2, ...）继续探测，返回成功创建的文件句柄。
func uniqueName(name string) (*os.File, error) {
	for i := 0; ; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s%s%d", name, seqSeparator, i)
		}
		f, err := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, filePerm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf(MsgPrefix+"create %s: %w", candidate, err)
		}
	}
}

// naturalBoundaryMaxPeriod 是自然边界对齐（D2）适用的最大周期（DESIGN
// §4.2 DA-1 修订注，2026-11-13 审计）：RotationTime ≤ 24h（含 24h 整数倍）
// 边界按当日午夜自然对齐（24h 周期恰为午夜切分）；> 24h 改为周期递推锚定
// （自上一计划边界严格 + 周期递推，size/SIGHUP 提前切分不顺延计划边界），
// 否则非 24h 整数倍周期的稳态会静默退化为 24h。24h 同时是 CLI
// --rotation-time 的默认值（cmd/root.go §3.2 表）——两者语义独立
// （算法分支阈值 ≠ 展示层默认值），刻意不共享常量。
const naturalBoundaryMaxPeriod = 24 * time.Hour

// boundaryAfter 计算 t 之后的下一个时间切分点。RotationTime <= 0 时返回零值（禁用）。
// d <= 24h：D2 自然边界对齐（如 24h 周期 → 午夜切分，而非"t + 周期"），行为不变。
// d > 24h：周期递推锚定（2026-11-13 审计 DA-1 修订），见函数内注释。
func (r *Rotator) boundaryAfter(t time.Time) time.Time {
	d := r.cfg.RotationTime
	if d <= 0 {
		return time.Time{}
	}
	// d > 24h：周期递推锚定（2026-11-13 审计 DA-1 修订）。锚点为上一计划
	// 边界（r.nextRotate，由 New/rotate 维护）：返回递推序列（锚点 + k×d）上
	// 严格晚于 t 的最小边界——准点/迟到切分按 k 递推（跳过已错过的边界），
	// size/SIGHUP 提前切分保持即将到来的计划边界不漂移。递推以绝对时长
	// Add（不随 DST 墙钟平移）。旧实现每日重新午夜锚定，d > 24h 且非 24h
	// 整数倍时稳态周期静默退化为 24h；d 为 24h 整数倍时两种算法结果一致。
	// New() 首次调用时 nextRotate 为零值，落入下方 D2 公式产生首边界
	// （启动日午夜 + d），保持启动语义连续。
	if d > naturalBoundaryMaxPeriod && !r.nextRotate.IsZero() {
		prev := r.nextRotate
		if prev.After(t) {
			return prev
		}
		k := int64(t.Sub(prev)/d) + 1
		return prev.Add(time.Duration(k) * d)
	}
	// d <= 24h（及 d > 24h 的首边界）：D2 自然边界对齐公式。
	base := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	n := int64(t.Sub(base) / d)
	next := base.Add(time.Duration(n+1) * d)
	if !next.After(t) {
		next = next.Add(d)
	}
	return next
}

// now 返回按配置时区归一化的当前时间（Config.Now 注入优先，供测试控制；
// 注入检查先行短路，避免测试路径每次浪费一次 time.Now syscall）。
func (r *Rotator) now() time.Time {
	var t time.Time
	if r.cfg.Now != nil {
		t = r.cfg.Now()
	} else {
		t = time.Now()
	}
	if r.cfg.LocalTime {
		return t.Local()
	}
	return t.UTC()
}

// formatName 按 pattern 生成 t 时刻的日志文件名（真 strftime 语义）：
// 仅 §3.3 六个占位符参与时间格式化，其余字符保持字面量。
//
// 禁止改为 time.Format(parsePattern(pattern)) 整体格式化——Go layout 会把路径中
// 的字面数字解释为时间 token（"1"月/"2"日/"15"时/"2006"年等），
// 如 /data2/ 会被格式化成 /data13/、字面量 "2006" 会被级联替换为年份。
func (r *Rotator) formatName(t time.Time) string {
	pattern := r.cfg.Pattern
	if !strings.ContainsRune(pattern, '%') {
		return pattern
	}
	var b strings.Builder
	b.Grow(len(pattern) + 8)
	for i := 0; i < len(pattern); {
		if pattern[i] == '%' && i+1 < len(pattern) {
			if layout, ok := strftimeReplacements[pattern[i:i+2]]; ok {
				b.WriteString(t.Format(layout))
				i += 2
				continue
			}
		}
		b.WriteByte(pattern[i])
		i++
	}
	return b.String()
}
