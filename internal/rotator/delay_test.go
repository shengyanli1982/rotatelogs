package rotator

// delay_test.go —— C1 延迟压缩测试族（T-C1-1/2/3/4/6，规格 §8.3 / 分册 03 §2；
// T-C1-5 校验面在 validate_test.go 库层 + cmd/root_test.go execute 层双层钉住）。
//
// 测试纪律同 backlog_test.go（分册 05 §1、03 §2）：真实文件系统 + 包级注入点
// （ioCopy），禁止 mock 文件系统；新测试禁止 t.Skip（D5，双平台真绿）；禁止
// Unix 权限/句柄语义假设；同包测试串行（全仓零 t.Parallel）保证注入点替换
// 窗口安全。时间场景用 Config.Now 注入 + os.Chtimes 摆布 ModTime（DA-2）。
//
// Windows 句柄债归一（既有 SKIP6 债，非本测试族修复范围）：压缩"成功"后
// os.Remove(src) 因 src 句柄仍开而失败、src 残留——断言以 .gz 产物为准，
// 需要"src 消失"作为前提的场景由测试侧显式删除归一（与 backlog_test.go
// TestBacklogConvergence 同款处理）。

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompressDelayLatestUncompressed 钉住 T-C1-1/A7（规格 §5.2，H4"直压
// 抑制是删调用不是加逻辑"）：C1 开启时连续 N 次切分，任一时刻全序最新归档
// （刚切分文件）保持未压缩，且抑制是纯删调用——零替代机制（零新增扫描/
// goroutine/定时器，P4）。
//
// 白盒隔离说明：pendingHint 预清零 + 无清理配置 → rotate 步骤 9 门控关闭 →
// 全程零扫描，本测试断言面仅归因步骤 8 直压抑制；"最新归档在扫描侧被排除
// 出补压候选集"（§5.3）由 T-C1-2/T-C1-4 钉住——同链任务分工，避免跨任务
// 语义耦合（T-M2-2 阶段补压排除尚未接入）。
func TestCompressDelayLatestUncompressed(t *testing.T) {
	t.Run("suppression-across-rotations", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:       filepath.Join(dir, "app.log"),
			MaxSize:       10,
			Compress:      true,
			CompressDelay: true,
			Now:           func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		// 白盒隔离（见函数 doc）：清掉 New 的启动首扫置位（置位点 a），
		// 无清理配置下步骤 9 门控恒关。
		r.pendingHint.Store(false)

		_, err = r.Write([]byte("0123456789")) // 写满，后续以 RotateFlag 驱动切分
		require.NoError(t, err)

		base := archiveScanCount
		const rotations = 3
		// 固定名 pattern 的归档名推进：rotate k 归档 app.log[.k-1]（uniqueName
		// 序号探测，拆卸为零 → 名字单调推进）。
		archived := [rotations]string{"app.log", "app.log.1", "app.log.2"}
		for i := 0; i < rotations; i++ {
			rotateOnce(t, r, "x")
			r.compressWg.Wait() // 收敛观察窗：若直压未被抑制，.gz 必在此显现
			p := filepath.Join(dir, archived[i])
			assert.FileExists(t, p,
				"第 %d 次切分：刚切分文件（全序最新归档）必须保持存在（延迟中）", i+1)
			assert.NoFileExists(t, p+gzSuffix,
				"第 %d 次切分：全序最新归档禁止被压缩（A7，直压抑制 §5.2）", i+1)
		}
		assert.Equal(t, 0, archiveScanCount-base,
			"抑制是纯删调用：零新增扫描（G2/P4，禁止替代机制）")
		assert.False(t, r.pendingHint.Load(),
			"无置位事件（无直压即无 skip/失败）时 hint 保持清零")
		assert.False(t, r.compressBusy.Load(), "全程禁止发起任何压缩")
		for _, n := range listNames(t, dir) {
			assert.False(t, strings.HasSuffix(n, gzSuffix),
				"C1 开启健康态禁止出现任何 .gz：%s", n)
		}
	})

	t.Run("delay-off-direct-compression-intact", func(t *testing.T) {
		// 对照面（T-M2-2 检视断言）：C1 关闭（零值）时步骤 8 仅多一个布尔
		// 判断，直压行为与 M1 定型逐位一致——刚切分文件照常 .gz 化。
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  10,
			Compress: true, // CompressDelay=false（零值）
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)

		rotateOnce(t, r, "x") // 归档 app.log → 步骤 8 直压
		r.compressWg.Wait()

		gz := filepath.Join(dir, "app.log") + gzSuffix
		assert.FileExists(t, gz, "C1 off：步骤 8 直压必须保持（.gz 产出）")
		assert.Equal(t, []byte("0123456789"), gunzipFile(t, gz),
			".gz 必须完整可还原（§14.1-7）")
	})
}
