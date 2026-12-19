package rotator

// backlog_test.go —— C3 压缩积压补偿测试族（T-C3-1..11，规格 §8.3 / 分册 02 §2）。
//
// 测试纪律（分册 05 §1、02 §2）：真实文件系统 + 包级注入点（ioCopy），
// 禁止 mock 文件系统；新测试禁止 t.Skip（D5，双平台真绿）；禁止 Unix
// 权限/句柄语义假设（不用 chmod 0500、不对 O_WRONLY 句柄 Truncate）；
// 同包测试串行（全仓零 t.Parallel）保证注入点替换窗口安全。
//
// Windows 句柄债归一（既有隔离债，非本测试族修复范围）：Windows 上
// compressStream 末尾 os.Remove(src) 因 src 句柄仍开而失败（SKIP6 压缩族
// 既有失败根因）——压缩"成功"后 src 残留且该失败出口经 noteCompressFailure
// 记账/置位。本文件断言以 .gz 产物/账本/pendingHint 状态为准，不依赖 src
// 删除语义；需要"src 消失"作为前提的场景由测试侧显式删除归一（见各测试
// 注释），使双平台走同一断言路径。

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errInjectedCompress 是 ioCopy 失败注入的确定性错误：verbose 格式断言的
// <err> 字面与之一致（规格 §4.5 "<err> 为底层错误文本"）。
var errInjectedCompress = errors.New("injected compress failure")

// captureStderr 在 fn 执行窗口内将 os.Stderr 交换到临时文件并返回捕获的
// 全部输出（复用既有 stderr 捕获模式的同包串行纪律：窗口内异步警告源必须
// 已由 fn 内的 compressWg.Wait 收敛）。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr-capture")
	require.NoError(t, err)
	old := os.Stderr
	os.Stderr = f
	fn()
	os.Stderr = old
	require.NoError(t, f.Close())
	data, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return string(data)
}

// ledgerCount 读取指定路径的重试账本累计值（白盒，mu 下读取）。
func ledgerCount(r *Rotator, path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.compressAttempts[archiveKey{dir: filepath.Dir(path), name: filepath.Base(path)}]
}

// TestCompressRetryLimit 钉住 T-C3-3/A3 有界重试的计数面（规格 §4.3）：
// 持续失败注入下，同一归档的压缩尝试恰为 CompressMaxAttempts 次、账本
// 累计到上限、源文件保留、pendingHint 置位、busy 可恢复、无半成品 .gz。
// 达上限后"已放弃归档禁止再发起补压"的选择侧排除由 abandoned-not-reselected
// 子测试（T-M1-4，依赖 maintainArchives）钉住。
func TestCompressRetryLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log.1")
	require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))

	old := ioCopy
	calls := 0
	ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		calls++
		return 0, errInjectedCompress
	}
	defer func() { ioCopy = old }()

	r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log")}}
	require.Nil(t, r.compressAttempts, "健康态账本必须为 nil（懒创建，P3）")
	for i := 1; i <= CompressMaxAttempts; i++ {
		r.compressAsync(path)
		r.compressWg.Wait()
		require.Equal(t, i, calls, "每次失败出口恰经一次压缩尝试")
		require.Equal(t, i, ledgerCount(r, path), "第 %d 次失败后账本累计必须为 %d", i, i)
	}
	assert.Equal(t, CompressMaxAttempts, calls, "同一归档压缩尝试必须恰为 %d 次（A3）", CompressMaxAttempts)
	assert.Equal(t, []byte("data"), readFile(t, path), "失败源文件必须保留")
	assert.True(t, r.pendingHint.Load(), "失败出口必须置位 pendingHint（置位点 c）")
	assert.False(t, r.compressBusy.Load(), "busy 必须复位，压缩能力可恢复")
	assert.NoFileExists(t, path+gzSuffix, "失败产物必须被清理，无半成品 .gz")
}

// TestCompressVerboseFormats 钉住 T-C3-3/规格 §4.5 verbose 三格式契约：
// 逐字字面（retry 的 <n> 为本次失败后累计 1/2；give up 在达上限时输出）、
// 单行、MsgPrefix 恰一次、仅 -v 门控（Verbose=false 零输出）。格式字面中的
// 3 经 CompressMaxAttempts 构造（常量绑定，draft-3 D2b）。
func TestCompressVerboseFormats(t *testing.T) {
	dir := t.TempDir()

	t.Run("busy-skip-unchanged", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.1")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log"), Verbose: true}}
		r.compressBusy.Store(true)
		out := captureStderr(t, func() { r.compressAsync(path) })
		r.compressBusy.Store(false)
		require.Equal(t, MsgPrefix+"compress busy, skipping "+path+"\n", out,
			"§4.5 第一行：既有文本不变，单行")
		assert.Equal(t, 1, strings.Count(out, MsgPrefix), "前缀恰一次")
	})

	t.Run("retry-then-give-up", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.2")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) { return 0, errInjectedCompress }
		defer func() { ioCopy = old }()

		r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log"), Verbose: true}}
		for n := 1; n <= CompressMaxAttempts; n++ {
			out := captureStderr(t, func() {
				r.compressAsync(path)
				r.compressWg.Wait()
			})
			var want string
			if n < CompressMaxAttempts {
				want = fmt.Sprintf("%scompress retry %s (attempt %d/%d): %v\n",
					MsgPrefix, path, n, CompressMaxAttempts, errInjectedCompress)
			} else {
				want = fmt.Sprintf("%scompress give up %s after %d attempts: %v\n",
					MsgPrefix, path, CompressMaxAttempts, errInjectedCompress)
			}
			require.Equal(t, want, out, "§4.5 第 %d 次失败格式（单行、逐字）", n)
			assert.Equal(t, 1, strings.Count(out, MsgPrefix), "前缀恰一次")
		}
	})

	t.Run("silent-without-verbose", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.3")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) { return 0, errInjectedCompress }
		defer func() { ioCopy = old }()

		r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log")}} // Verbose=false
		out := captureStderr(t, func() {
			r.compressAsync(path)
			r.compressWg.Wait()
		})
		require.Empty(t, out, "仅 -v 门控：非 Verbose 零输出")
	})
}

// TestPendingHintSetPaths 钉住 T-C3-9（H1 置位点全覆盖——"置位点遗漏是
// 正确性风险"）：skip-if-busy（置位点 b，不记账——跳过不是压缩尝试）与
// 压缩失败全部出口（置位点 c：compressStream err / openCompressPair 失败 /
// panic 兜底，凡产生未压缩归档的失败出口均置位+记账）。重启路径（置位点 a）
// 由 restart-leftover 子测试（T-M1-4 补齐，依赖 New 置位与首扫）钉住；
// 清零点唯一性由 TestPendingHintScanGating 钉住。
func TestPendingHintSetPaths(t *testing.T) {
	dir := t.TempDir()

	t.Run("skip-if-busy", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.1")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		r := &Rotator{}
		require.False(t, r.pendingHint.Load(), "初值必须未置位")
		r.compressBusy.Store(true)
		r.compressAsync(path) // CAS 失败分支
		assert.True(t, r.pendingHint.Load(), "skip-if-busy 必须置位（置位点 b）")
		assert.Nil(t, r.compressAttempts, "跳过不是压缩尝试：禁止记账")
		r.compressBusy.Store(false)
	})

	t.Run("stream-failure", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.2")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) { return 0, errInjectedCompress }
		defer func() { ioCopy = old }()

		r := &Rotator{}
		r.compressAsync(path)
		r.compressWg.Wait()
		assert.True(t, r.pendingHint.Load(), "compressStream 失败出口必须置位（置位点 c）")
		assert.Equal(t, 1, ledgerCount(r, path), "失败必须记账")
	})

	t.Run("open-pair-failure", func(t *testing.T) {
		missing := filepath.Join(dir, "nonexistent.log")
		r := &Rotator{}
		r.compressAsync(missing)
		r.compressWg.Wait()
		assert.True(t, r.pendingHint.Load(), "openCompressPair 失败出口必须置位（置位点 c）")
		assert.Equal(t, 1, ledgerCount(r, missing), "打开失败同样记账（凡产生未压缩归档的失败出口）")
		assert.False(t, r.compressBusy.Load(), "busy 必须复位")
	})

	t.Run("panic-fallback", func(t *testing.T) {
		path := filepath.Join(dir, "app.log.3")
		require.NoError(t, os.WriteFile(path, []byte("data"), filePerm))
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
			panic("injected compress panic")
		}
		defer func() { ioCopy = old }()

		r := &Rotator{}
		r.compressAsync(path)
		r.compressWg.Wait()
		assert.True(t, r.pendingHint.Load(), "panic 兜底出口必须置位（置位点 c）")
		assert.Equal(t, 1, ledgerCount(r, path), "panic 兜底同样记账")
		assert.NoFileExists(t, path+gzSuffix, "既有 panic 半成品清理契约不回归")
		assert.Equal(t, []byte("data"), readFile(t, path), "源文件保留供重试")
	})
}
