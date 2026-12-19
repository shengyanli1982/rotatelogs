package rotator

import "time"

// Config 定义 Rotator 的全部配置项。
// 由 cmd 层从 cobra flags 解析后填充。
// validate tag 是字段级校验规则（Addendum 2 §3.1），由 Validate() 统一执行；
// Symlink 刻意不加 filepath tag——validator 该类 tag 平台相关，跨平台误报。
type Config struct {
	// Pattern 是文件名模板，使用 strftime 格式。
	// 必填。示例: "/var/log/app/app-%Y-%m-%d.log"
	Pattern string `validate:"required"`

	// MaxSize 是单个文件最大字节数。0 表示不限制。
	// 由 --max-size (MB) × 1024 × 1024 计算得出。
	MaxSize int64 `validate:"gte=0"`

	// ByteAlign 启用大小切分的行边界对齐（--byte-align，D1 修订 2026-12-04）。
	// true 时 MaxSize 为软上限：大小切分仅在最后写入字节为 '\n' 时触发，
	// 跨界写入切分到剩余容量后的首个行尾，不含 '\n' 的数据永不切分；
	// false（零值）保持原 D1 字节精确切分行为。
	ByteAlign bool

	// RotationTime 是时间切分周期。0 表示禁用时间切分。
	RotationTime time.Duration `validate:"gte=0"`

	// MaxBackups 是保留的最大备份文件数。0 表示不删除。
	MaxBackups int `validate:"gte=0"`

	// MaxAge 是保留的最大天数。0 表示不删除。
	MaxAge int `validate:"gte=0"`

	// Compress 启用切分后异步 gzip 压缩。
	Compress bool

	// CompressDelay 启用延迟压缩（C1，规格 §5，opt-in，默认 false）。
	// true 时刚切分文件（统一扫描全序最新归档）保持未压缩，供 tail -f /
	// 旧式采集器跨轮转读取：rotate 步骤 8 直压被抑制（§5.2），压缩仅经
	// 统一扫描补压路径发起，且最新归档被排除出补压候选集（§5.3）；下一
	// 次切分产生更新归档后自然降级为待补压。清理语义不变：延迟中归档
	// 不豁免 MaxAge/MaxBackups（D3）。必须与 Compress 同时为 true
	// （M8 跨字段校验，validate.go）；false（零值）时全部行为与仅 C3
	// 时逐位一致（关闭态零成本契约）。
	CompressDelay bool

	// Symlink 是指向当前文件的符号链接路径。空字符串表示不维护。
	Symlink string

	// StatsFile 是统计快照出口文件路径（C4，规格 §6，opt-in，实验性
	// Experimental，§6.7 承诺级别）。字面量路径：禁止 strftime 渲染（与
	// Pattern 语义正交）；相对路径按进程工作目录解释；空（零值）=禁用——
	// 禁止产生任何文件、goroutine、分配或外部行为差异（三零，01 G3；
	// 关闭态 mu 下计数累计属纯内存写入，不属行为差异，§6.1 F6 口径）。
	// 启用时仅由两类事件触发快照写（切分完成/压缩尝试完成，D4 事件模型：
	// 无信号/定时器/HTTP/启动写/Close 终态写）：锁内 ≤80B 值拷贝快照 +
	// 锁外 json.Marshal v1（8 字段，version=1）+ ".tmp"+Rename 原子替换；
	// 写失败仅 verbose 单行警告，禁止影响主路径与退出码（§6.5）。
	// 校验：M9b 基名禁撞归档 glob 三变体（Validate 静态阶段）；M9a 与
	// stats+".tmp" 禁撞日志/Symlink 槽位（New 阶段，checkStatsFileDistinct）。
	StatsFile string

	// Verbose 启用切分事件输出到 stderr。
	Verbose bool

	// LocalTime 使用本地时间（默认 UTC）。
	LocalTime bool

	// Now 返回当前时间。仅用于测试注入，生产环境为 nil（使用 time.Now）。
	Now func() time.Time
}
