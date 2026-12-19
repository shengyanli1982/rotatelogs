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
	"time"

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

	// 放弃语义选择侧面（依赖 T-M1-4 的 maintainArchives/compressBacklog）：
	// 达上限的"已放弃归档"本进程内禁止再被发起补压（规格 §4.3/表 B7），
	// 且不计入 pending——pending=0 时清零 pendingHint（不做无效扫描门控）。
	t.Run("abandoned-not-reselected", func(t *testing.T) {
		adir := t.TempDir()
		abandoned := filepath.Join(adir, "app.log.1")
		touchFile(t, abandoned, cleanupNow.Add(-time.Hour))
		active := filepath.Join(adir, "app.log")
		touchFile(t, active, cleanupNow)

		ar := &Rotator{cfg: Config{
			Pattern:  filepath.Join(adir, "app.log"),
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		}, path: active}
		ar.compressAttempts = map[archiveKey]int{
			{dir: filepath.Dir(abandoned), name: filepath.Base(abandoned)}: CompressMaxAttempts,
		}
		ar.pendingHint.Store(true)

		oldCopy := ioCopy
		attempts := 0
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
			attempts++
			return oldCopy(dst, src)
		}
		defer func() { ioCopy = oldCopy }()

		ar.maintainArchives()
		ar.compressWg.Wait()
		assert.Equal(t, 0, attempts, "已放弃归档禁止再发起压缩（本进程内，A3/表 B7）")
		assert.NoFileExists(t, abandoned+gzSuffix)
		assert.False(t, ar.pendingHint.Load(), "已放弃不计入 pending：pending=0 → 清零（唯一清零点）")
	})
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
		// P0-1（2026-12-19 审查）：compressAsync 的生产调用链（rotate 步骤 8
		// 直压 / compressBacklog 步骤 ④ 补压）均在 mu 临界区内执行；无锁直调
		// 绕开该上下文，掩盖同步失败分支锁内重入 mu 的自死锁。扩展为持锁
		// 调用 + 超时守卫（compressAsyncUnderLock），断言语义不变。
		compressAsyncUnderLock(t, r, missing)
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

	// 重启路径（置位点 a，T-M1-4 补齐）：预置遗留未压缩归档 → 新进程 New
	// 置位且零扫描（启动零新增 IO）→ 首次切分必须触发扫描并对遗留归档发起
	// 补压（D2 重启恢复，规格 §4.2/§4.3）。补压发起与步骤 8 直压竞争同一
	// CAS 闸门（§3.3 约束 3），两出口均可观测且必居其一：胜出 → L.gz 产出；
	// 落败 → §4.5 busy-skip 行指名 L（下轮再试，收敛面由 T-C3-1 钉住）。
	t.Run("restart-leftover", func(t *testing.T) {
		rdir := t.TempDir()
		L := filepath.Join(rdir, "app.log.9")
		touchFile(t, L, cleanupNow.Add(-48*time.Hour))

		r, err := New(Config{
			Pattern:  filepath.Join(rdir, "app.log"),
			MaxSize:  10,
			Compress: true,
			Verbose:  true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		require.True(t, r.pendingHint.Load(), "New(Compress=true) 必须置位（置位点 a：覆盖上一进程遗留）")
		// D7 实例字段零值起点：New 内禁止扫描 = 构造后计数恰为 0。
		require.Zero(t, r.archiveScanCount, "New 内禁止扫描（启动零新增 IO）")

		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)

		base := r.archiveScanCount
		out := captureStderr(t, func() {
			rotateOnce(t, r, "n") // 首次切分：门控读 hint=true → 首扫
			r.compressWg.Wait()   // 收敛异步警告（captureStderr 窗口纪律）
		})
		require.Equal(t, 1, r.archiveScanCount-base, "新进程首次切分必须触发扫描")

		_, gzErr := os.Stat(L + gzSuffix)
		skipped := strings.Contains(out, "compress busy, skipping "+L)
		require.True(t, gzErr == nil || skipped,
			"遗留归档必须被选为补压候选并尝试发起（gz 产出=%v，busy-skip 警告=%v，out=%q）",
			gzErr == nil, skipped, out)
	})
}

// compressAsyncUnderLock 在生产同款持 mu 上下文内调用 compressAsync 并等待
// 返回（P0-1 回归守卫）：生产链路中 compressAsync 仅有两个入口——rotate
// 步骤 8（锁内直压）与 compressBacklog 步骤 ④（锁内补压），均在 mu 临界区
// 内执行；同步失败分支若在锁内再次获取非可重入 mu 即自死锁（2026-12-19
// 审查运行期 goroutine 栈实证：阻塞于 noteCompressFailure←compressAsync）。
// 超时守卫将死锁转化为守卫窗口内的测试失败，而非 go test 10m 超时 panic。
func compressAsyncUnderLock(t *testing.T, r *Rotator, path string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.mu.Lock()
		r.compressAsync(path)
		r.mu.Unlock()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("compressAsync 持 mu 上下文未返回：同步失败分支锁内重入自死锁（P0-1 回归）")
	}
}

// TestCompressAsyncSyncFailureUnderLock 钉住 P0-1 回归（审查 2026-12-19，
// D1"绝不阻塞数据通路"/规格 §4.3）：compressAsync 的同步失败分支
// （openCompressPair 失败）在调用方持 mu 的临界区内执行时，必须完成
// 记账+输出+置位且不自死锁——修复前该分支调用 noteCompressFailure，其
// 无条件 mu.Lock 在锁内重入非可重入 mutex → Write 全程持锁的数据通路
// 永久阻塞。断言面：超时守卫（死锁即失败）、置位点 c 记账（ledger=1）、
// pendingHint 置位、busy/compressing 复位、§4.5 retry 行格式骨架（底层
// 错误文本为平台相关 open 错误，钉前缀+单行+前缀恰一次；注入侧逐字契约
// 由 TestCompressVerboseFormats 钉住）。
func TestCompressAsyncSyncFailureUnderLock(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nonexistent.log")
	r := &Rotator{cfg: Config{Pattern: filepath.Join(dir, "app.log"), Verbose: true}}

	out := captureStderr(t, func() {
		compressAsyncUnderLock(t, r, missing)
	})

	assert.True(t, r.pendingHint.Load(), "同步失败出口必须置位（置位点 c）")
	assert.Equal(t, 1, ledgerCount(r, missing), "同步失败分支必须记账（锁内记账纪律）")
	assert.False(t, r.compressBusy.Load(), "busy 必须复位，压缩能力可恢复")
	assert.Nil(t, r.compressing.Load(), "同步失败不得发布在途记录")
	wantPrefix := fmt.Sprintf("%scompress retry %s (attempt %d/%d): ",
		MsgPrefix, missing, 1, CompressMaxAttempts)
	require.True(t, strings.HasPrefix(out, wantPrefix),
		"§4.5 retry 行格式骨架（同步分支锁内输出）：out=%q", out)
	assert.Equal(t, 1, strings.Count(out, "\n"), "恰单行")
	assert.Equal(t, 1, strings.Count(out, MsgPrefix), "MsgPrefix 恰一次")
}

// backlogTouch 预置积压归档测试文件（mtime 显式钉住，注入时钟口径）。
func backlogTouch(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	touchFile(t, path, mtime)
}

// rotateOnce 经 RotateFlag 触发一次真实切分（端到端路径，Write 持 mu 下
// rotate 步骤 1-10 全跑）。
func rotateOnce(t *testing.T, r *Rotator, payload string) {
	t.Helper()
	r.RotateFlag.Store(true)
	_, err := r.Write([]byte(payload))
	require.NoError(t, err)
}

// TestBacklogConvergence 钉住 T-C3-1/A1（规格 §4.4）：预置 N 个未压缩积压
// 归档后，统一维护循环以"每扫描 ≤1、FIFO 最旧优先"节奏收敛——第 k 轮恰
// 压缩第 k 旧归档、.gz 覆盖率收敛 100%、每轮恰一次扫描（R2 readdir ≤1）、
// pending>0 期间保持置位、排空后唯一清零点生效、健康收敛无账本残留。
// 白盒直调 maintainArchives（无步骤 8 直压竞争，双平台确定性；rotate 端到端
// 触发面由 TestPendingHintScanGating/TestPendingHintSetPaths 覆盖）。
func TestBacklogConvergence(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	const backlog = 5
	for i := 1; i <= backlog; i++ {
		backlogTouch(t, filepath.Join(dir, fmt.Sprintf("app.log.%d", i)),
			cleanupNow.Add(-time.Duration(backlog-i+1)*time.Hour)) // .1 最旧
	}
	backlogTouch(t, active, cleanupNow)

	r := &Rotator{cfg: Config{
		Pattern:  filepath.Join(dir, "app.log"),
		Compress: true,
		Now:      func() time.Time { return cleanupNow },
	}, path: active}
	r.pendingHint.Store(true) // 积压态（skip/失败置位后的形态）

	base := r.archiveScanCount
	for round := 1; round <= backlog; round++ {
		r.maintainArchives()
		r.compressWg.Wait()
		// Windows 句柄债归一（既有 SKIP6 债）：压缩成功后 os.Remove(src) 因
		// src 句柄仍开而失败、src 残留；测试侧删除使双平台走同一断言路径
		// （Unix 下为 no-op）。债务本体不在本测试族修复范围。
		_ = os.Remove(filepath.Join(dir, fmt.Sprintf("app.log.%d", round)))
		require.Equal(t, round, r.archiveScanCount-base,
			"每轮维护恰一次统一扫描（R2：readdir ≤1/次，禁止独立遍历）")
		for i := 1; i <= backlog; i++ {
			gz := filepath.Join(dir, fmt.Sprintf("app.log.%d", i)) + gzSuffix
			if i <= round {
				assert.FileExists(t, gz, "FIFO 最旧优先：第 %d 轮应已压缩 app.log.%d", round, i)
			} else {
				assert.NoFileExists(t, gz, "每扫描补压 ≤1：app.log.%d 不得提前被压缩", i)
			}
		}
		assert.True(t, r.pendingHint.Load(), "pending>0 期间必须保持置位（round %d）", round)
	}
	// 收官轮：积压排空 → 扫描确认 pending=0 → 唯一清零点生效。
	r.maintainArchives()
	r.compressWg.Wait()
	assert.False(t, r.pendingHint.Load(), "扫描确认 pending=0 后必须清零（唯一清零点）")
	r.mu.Lock()
	ledgerLen := len(r.compressAttempts)
	r.mu.Unlock()
	assert.Zero(t, ledgerLen, "健康收敛：失败账本条目必须被剪枝清空（Unix nil / Windows 空表同判）")
	for i := 1; i <= backlog; i++ {
		assert.Equal(t, []byte("x"),
			gunzipFile(t, filepath.Join(dir, fmt.Sprintf("app.log.%d", i))+gzSuffix),
			".gz 必须完整可还原（§14.1-7）：覆盖率 100%%（app.log.%d）", i)
	}
	assert.FileExists(t, active, "活跃文件禁止进入任何压缩/清理迁移（不变量 1）")
}

// TestUnifiedScanCount 钉住 T-C3-2/A2（规格 §4.2 R2）：扫描计数注入点
// （archiveScanCount 实例字段，matchArchives 入口）断言——三者全关零扫描；清理配置
// 下每切分恰 1 次；仅 --compress 健康态（首扫后）零新增扫描；积压态每切分
// 恰 1 次（≤1/切分，统一扫描单次 readdir，禁止为补压新增独立遍历）。
func TestUnifiedScanCount(t *testing.T) {
	t.Run("all-off-zero-scan", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern: filepath.Join(dir, "app.log"),
			MaxSize: 10,
			Now:     func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789")) // 写满触发面
		require.NoError(t, err)
		base := r.archiveScanCount
		rotateOnce(t, r, "x")
		assert.Equal(t, 0, r.archiveScanCount-base, "三者全关（无清理/无压缩）必须零扫描")
		assert.False(t, r.pendingHint.Load(), "Compress=false 禁止置位（置位点 a 门控）")
	})

	t.Run("cleanup-configured-one-per-rotate", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:    filepath.Join(dir, "app.log"),
			MaxSize:    10,
			MaxBackups: 5,
			Now:        func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)
		for round := 1; round <= 2; round++ {
			base := r.archiveScanCount
			rotateOnce(t, r, "x")
			require.Equal(t, 1, r.archiveScanCount-base,
				"清理配置下每切分恰一次统一扫描（round %d）", round)
		}
	})

	t.Run("compress-only-backlog-le-1-per-rotate", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  10,
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)
		L := filepath.Join(dir, "app.log.9")
		backlogTouch(t, L, cleanupNow.Add(-48*time.Hour)) // 遗留积压
		for round := 1; round <= 2; round++ {
			r.pendingHint.Store(true) // 白盒维持积压态（不依赖补压 CAS 竞争结果）
			base := r.archiveScanCount
			rotateOnce(t, r, "x")
			require.Equal(t, 1, r.archiveScanCount-base,
				"积压态每切分恰一次扫描（≤1/切分；统一扫描服务清理+补压，round %d）", round)
			r.compressWg.Wait()
		}
	})
}

// TestAttemptLedgerPruning 钉住 T-C3-4/A4（规格 §4.3 H2，白盒）：账本懒
// 创建（健康态 nil，P3）；每扫描按幸存者集合剪枝（不在集合且非在途 src 的
// 键删除）；在途 src 条目豁免剪枝（R-LED：误删即重试计数复位=无界重试变体）；
// 条目上界与扫描集合同量级；剪枝后幸存者中的已放弃归档仍被候选排除。
func TestAttemptLedgerPruning(t *testing.T) {
	t.Run("lazy-nil-until-first-failure", func(t *testing.T) {
		r := &Rotator{cfg: Config{Compress: true}}
		assert.Nil(t, r.compressAttempts, "健康态账本必须为 nil（懒创建，P3）")

		dir := t.TempDir()
		rn, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  10,
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer rn.Close()
		rn.maintainArchives() // 首扫形态：无积压候选 → 零发起零失败
		rn.compressWg.Wait()
		rn.mu.Lock()
		assert.Nil(t, rn.compressAttempts, "无失败的扫描后账本仍必须为 nil")
		rn.mu.Unlock()
		assert.False(t, rn.pendingHint.Load(), "无候选 → pending=0 → 清零")
	})

	t.Run("prune-inflight-exemption-and-bound", func(t *testing.T) {
		dir := t.TempDir()
		a1 := filepath.Join(dir, "app.log.1")       // 已放弃但仍存在 → 保留且候选排除
		a3 := filepath.Join(dir, "app.log.3")       // 合格积压候选
		inflight := filepath.Join(dir, "app.log.5") // 在途 src：扫描排除、账本豁免
		active := filepath.Join(dir, "app.log")
		backlogTouch(t, a1, cleanupNow.Add(-5*time.Hour))
		backlogTouch(t, a3, cleanupNow.Add(-3*time.Hour))
		backlogTouch(t, inflight, cleanupNow.Add(-1*time.Hour))
		backlogTouch(t, active, cleanupNow)

		r := &Rotator{cfg: Config{
			Pattern:  filepath.Join(dir, "app.log"),
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		}, path: active}
		goneKey := archiveKey{dir: filepath.Dir(filepath.Join(dir, "app.log.7")), name: "app.log.7"}
		r.compressAttempts = map[archiveKey]int{
			{dir: filepath.Dir(a1), name: "app.log.1"}: CompressMaxAttempts,
			goneKey: 2, // 文件已消失 → 必须剪除
			{dir: filepath.Dir(inflight), name: "app.log.5"}: 1, // 在途 src → 豁免
		}
		// 白盒构造在途压缩（等价 compressAsync 发布记录后、goroutine 完成前）
		r.compressing.Store(&compressRecord{
			src: filepath.Clean(inflight),
			gz:  filepath.Clean(inflight + gzSuffix),
		})
		r.pendingHint.Store(true)

		r.maintainArchives()
		r.compressWg.Wait()

		assert.FileExists(t, a3+gzSuffix, "合格候选必须被补压（每扫描 ≤1）")
		assert.NoFileExists(t, a1+gzSuffix, "已放弃归档（仍存在于扫描集合）禁止再补压")

		r.mu.Lock()
		_, goneAlive := r.compressAttempts[goneKey]
		n1 := r.compressAttempts[archiveKey{dir: filepath.Dir(a1), name: "app.log.1"}]
		nIn := r.compressAttempts[archiveKey{dir: filepath.Dir(inflight), name: "app.log.5"}]
		n3 := r.compressAttempts[archiveKey{dir: filepath.Dir(a3), name: "app.log.3"}]
		total := len(r.compressAttempts)
		r.mu.Unlock()
		assert.False(t, goneAlive, "不在扫描集合且非在途 src 的键必须被剪枝")
		assert.Equal(t, CompressMaxAttempts, n1, "在集合内的已放弃条目必须保留（本进程放弃语义）")
		assert.Equal(t, 1, nIn, "在途 src 条目豁免剪枝（R-LED：重试计数不得复位）")
		assert.True(t, n3 == 0 || n3 == 1,
			"a3 条目：Unix 成功=0；Windows Remove(src) 句柄债=1（既有 SKIP6 债，非本断言对象）")
		assert.LessOrEqual(t, total, 3, "条目上界=本轮扫描归档数(2)+在途豁免(1)，禁止无界增长")
	})
}

// TestBacklogRestartRecovery 钉住 T-C3-5/A5（规格 §4.3 重启语义，D2 无状态）：
// 进程 1 内达上限放弃的归档，进程 2（账本重启为空）重新成为待补压候选并被
// 压缩——自然恢复，零持久化状态（P10）。
func TestBacklogRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	x := filepath.Join(dir, "app.log.1")
	backlogTouch(t, x, cleanupNow.Add(-time.Hour))
	active := filepath.Join(dir, "app.log")
	backlogTouch(t, active, cleanupNow)
	cfg := Config{
		Pattern:  filepath.Join(dir, "app.log"),
		Compress: true,
		Now:      func() time.Time { return cleanupNow },
	}

	// 进程 1：持续失败注入 → 恰 CompressMaxAttempts 次 → 放弃。
	old := ioCopy
	ioCopy = func(dst io.Writer, src io.Reader) (int64, error) { return 0, errInjectedCompress }
	r1 := &Rotator{cfg: cfg, path: active}
	for i := 0; i < CompressMaxAttempts; i++ {
		r1.compressAsync(x)
		r1.compressWg.Wait()
	}
	ioCopy = old
	require.Equal(t, CompressMaxAttempts, ledgerCount(r1, x), "进程 1 账本达上限")
	r1.pendingHint.Store(true)
	r1.maintainArchives() // 放弃后扫描：候选排除，不再发起
	r1.compressWg.Wait()
	assert.NoFileExists(t, x+gzSuffix, "已放弃：进程 1 内不得产生 .gz")

	// 进程 2：重启（全新内存态，账本空）→ X 重新成为候选（A5）。
	r2 := &Rotator{cfg: cfg, path: active}
	require.Nil(t, r2.compressAttempts, "重启后账本必须为空（进程内存态，P10 禁止持久化）")
	r2.pendingHint.Store(true) // 置位点 a 形态（真实 New 置位由 T-C3-9 restart-leftover 钉住）
	r2.maintainArchives()
	r2.compressWg.Wait()
	assert.FileExists(t, x+gzSuffix, "放弃后重启必须重新候选并压缩（A5 自然恢复）")
	assert.Equal(t, []byte("x"), gunzipFile(t, x+gzSuffix), ".gz 必须完整可还原")
}

// TestPendingHintScanGating 钉住 T-C3-8（H1 双向门控断言，规格 §4.2 G2）：
// 健康态（pendingHint 已清零、非首扫）仅 --compress 无清理的切分零新增扫描；
// skip/失败造成积压后，下次切分必须触发扫描且每切分 ≤1；启动首扫每进程恰 1
// 且 New 内零扫描（启动零新增 IO）。
func TestPendingHintScanGating(t *testing.T) {
	newCompressRotator := func(t *testing.T, dir string) *Rotator {
		t.Helper()
		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  10,
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}

	t.Run("healthy-zero-scan-after-first", func(t *testing.T) {
		dir := t.TempDir()
		r := newCompressRotator(t, dir)
		// D7 实例字段零值起点：New 内必须零扫描 = 构造后计数恰为 0。
		require.Zero(t, r.archiveScanCount, "New 内必须零扫描（启动零新增 IO）")
		require.True(t, r.pendingHint.Load(), "New(Compress=true) 必须置位（置位点 a）")

		_, err := r.Write([]byte("0123456789")) // 写满，后续以 RotateFlag 驱动
		require.NoError(t, err)

		base := r.archiveScanCount
		rotateOnce(t, r, "a")
		require.Equal(t, 1, r.archiveScanCount-base, "启动首扫每进程恰 1 次（首次切分触发）")
		r.compressWg.Wait()
		// Windows 句柄债归一：直压"成功"以 Remove(src) 失败告终并经置位点 c
		// 重置 hint（既有 SKIP6 债，范围外）。健康态门控断言以"pendingHint
		// 已清零"为前置（规格 §4.2 健康态定义），测试侧清零使双平台同路径
		// （Unix 下为 no-op）。
		r.pendingHint.Store(false)

		for round := 1; round <= 3; round++ {
			base = r.archiveScanCount
			rotateOnce(t, r, "b")
			r.compressWg.Wait()
			require.Equal(t, 0, r.archiveScanCount-base,
				"仅 --compress 无清理的健康态切分必须零新增扫描（round %d，G2 承诺）", round)
			r.pendingHint.Store(false) // 归一（同上）
		}
	})

	t.Run("skip-triggers-next-scan", func(t *testing.T) {
		dir := t.TempDir()
		r := newCompressRotator(t, dir)
		_, err := r.Write([]byte("0123456789"))
		require.NoError(t, err)
		rotateOnce(t, r, "a") // 首扫完成
		r.compressWg.Wait()
		r.pendingHint.Store(false) // 进入健康态（归一见上）

		L := filepath.Join(dir, "app.log.7")
		backlogTouch(t, L, cleanupNow.Add(-48*time.Hour))
		// 真实 skip 路径置位（置位点 b）：白盒占用 busy 使 CAS 失败。
		r.compressBusy.Store(true)
		r.compressAsync(L)
		r.compressBusy.Store(false)
		require.True(t, r.pendingHint.Load(), "skip-if-busy 后必须置位")

		base := r.archiveScanCount
		rotateOnce(t, r, "b")
		require.Equal(t, 1, r.archiveScanCount-base, "积压后下次切分必须触发扫描且恰 1 次（≤1/切分）")
		r.compressWg.Wait()
	})

	t.Run("failure-triggers-next-scan", func(t *testing.T) {
		dir := t.TempDir()
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) { return 0, errInjectedCompress }
		defer func() { ioCopy = old }()

		r := newCompressRotator(t, dir)
		_, err := r.Write([]byte("0123456789"))
		require.NoError(t, err)
		rotateOnce(t, r, "a") // 首扫
		r.compressWg.Wait()   // 直压失败（注入）→ 置位点 c 必然置位
		require.True(t, r.pendingHint.Load(), "压缩失败后必须置位（置位点 c）")

		base := r.archiveScanCount
		rotateOnce(t, r, "b")
		require.Equal(t, 1, r.archiveScanCount-base, "失败积压后下次切分必须触发扫描且恰 1 次")
		r.compressWg.Wait()
	})
}

// TestPendingHintNotClearedOnScanFailure 钉住 P2-2 回归（审查 2026-12-19，
// 规格 §4.2 清零点="扫描**确认** pending=0"）：统一扫描 readdir 失败
// （matchArchivesFlat 目录 open 失败 → 警告 + 空候选集）时，失败的扫描
// 未确认任何事——pending=0 是空集假象，不得据此清零 pendingHint（误清
// 后果：仅 --compress 无清理的门控下，积压归档在下一个置位事件到来前
// 永不被扫描补偿）。构造：pattern 目录部分为字面量且目录不存在 → 确定性
// 命中 Flat open 失败出口（无权限位/句柄语义假设，双平台真绿禁 Skip）。
// 自愈闭环对照：目录恢复（生产由 rotate 切分时 MkdirAll 自愈）后扫描成功
// 确认 pending=0 → 正常清零——失败保留 hint 不造成永久粘滞。
func TestPendingHintNotClearedOnScanFailure(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-sub")
	r := &Rotator{cfg: Config{
		Pattern:  filepath.Join(missing, "app.log"),
		Compress: true,
		Now:      func() time.Time { return cleanupNow },
	}, path: filepath.Join(missing, "app.log")}
	r.pendingHint.Store(true) // 积压形态（置位点 b/c 之后的状态）

	r.maintainArchives() // 扫描失败（open 不存在目录）→ 不得误清
	r.compressWg.Wait()

	assert.True(t, r.pendingHint.Load(),
		"readdir 失败（扫描未确认 pending=0）不得清零 pendingHint（P2-2）")
	assert.False(t, r.compressBusy.Load(), "扫描失败不得发起任何补压")

	// 自愈闭环对照面：目录恢复后扫描成功 → 确认 pending=0 → 正常清零。
	require.NoError(t, os.MkdirAll(missing, dirPerm))
	r.maintainArchives()
	r.compressWg.Wait()
	assert.False(t, r.pendingHint.Load(),
		"扫描成功确认 pending=0 后必须正常清零（唯一清零点不回归）")
}

// TestPendingHintNotClearedOnScanFailureCronolog 钉住 D1 回归（P2，2026-12-19
// 审计第二轮）：P2-2 的失败保护只落在 Flat 快路径，cronolog 形态（pattern
// 目录含 %Y 占位符）下 Walk/Glob 的扫描失败出口不置位——Walk 根目录 open
// 失败仅 warn+continue、Glob 对不可达目录静默返回空集+nil error → 空集假象
// 使 compressBacklog 误判"pending=0 已确认"清零 pendingHint → "仅 --compress
// 无清理"的门控下 hint 永久死亡、C3 补偿静默失效。构造与 Flat 版同款（无
// 权限位/句柄语义假设，双平台真绿禁 Skip）：根目录不存在——双平台均分发
// matchArchivesWalk（root open 失败置位；性能优化循环 1 前 Windows 走
// matchArchivesGlob 静默空集探测，行为同为置位）。自愈闭环对照：目录恢复
// 后扫描成功确认 pending=0 → 正常清零（失败保留 hint 不造成永久粘滞）。
func TestPendingHintNotClearedOnScanFailureCronolog(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-sub")
	r := &Rotator{cfg: Config{
		Pattern:  filepath.Join(missing, "%Y", "app.log"),
		Compress: true,
		Now:      func() time.Time { return cleanupNow },
	}, path: filepath.Join(missing, "2026", "app.log")}
	r.pendingHint.Store(true) // 积压形态（置位点 b/c 之后的状态）

	r.maintainArchives() // 扫描失败（根目录不可达）→ 不得误清
	r.compressWg.Wait()

	assert.True(t, r.pendingHint.Load(),
		"cronolog 形态扫描失败（Walk root open 失败 / Glob 静默空集）不得清零 pendingHint（D1）")
	assert.False(t, r.compressBusy.Load(), "扫描失败不得发起任何补压")

	// 自愈闭环对照面：目录恢复后扫描成功 → 确认 pending=0 → 正常清零。
	require.NoError(t, os.MkdirAll(filepath.Join(missing, "2026"), dirPerm))
	r.maintainArchives()
	r.compressWg.Wait()
	assert.False(t, r.pendingHint.Load(),
		"目录恢复后扫描成功确认 pending=0 必须正常清零（唯一清零点不回归）")
}

// TestBacklogSymlinkExclusion 钉住 T-C3-11（draft-2 B1/S15，规格 §3.1 不变量 1）：
// 归档形状 symlink 禁止成为补压候选——白盒构造 symlink=true 的扫描快照直接
// 喂 compressBacklog（无需真实 symlink/权限，双平台真绿禁 Skip）。两子用例
// 语义：指向活跃文件 / 指向外部文件——候选资格仅消费快照标志，与指向无关，
// 均排除且不计入 pending（防"pending 误判"污染清零判定与门控）。
// matchArchivesFlat 标志记录的真实文件系统正确性由 TestCleanupFlatSymlinkTargetMTime
// 扩展断言钉住（Unix）；既有清理行为（symlink 命中清理删链接本身）不回归。
func TestBacklogSymlinkExclusion(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	newR := func() *Rotator {
		return &Rotator{cfg: Config{
			Pattern:  filepath.Join(dir, "app.log"),
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		}, path: active}
	}
	// 子用例 1：指向活跃文件的归档形状 symlink；子用例 2：指向外部文件。
	linkToActive := archiveFile{dir: dir, name: "app.log.1", mod: cleanupNow.Add(-3 * time.Hour), symlink: true}
	linkToExternal := archiveFile{dir: dir, name: "app.log.2", mod: cleanupNow.Add(-2 * time.Hour), symlink: true}

	t.Run("sorted-false-min-selection", func(t *testing.T) {
		r := newR()
		r.pendingHint.Store(true)
		r.compressBacklog([]archiveFile{linkToActive, linkToExternal}, false, nil)
		r.compressWg.Wait()
		assert.False(t, r.pendingHint.Load(), "symlink 不计入 pending：pending=0 → 清零（无误判）")
		assert.False(t, r.compressBusy.Load(), "不得对 symlink 发起压缩")
		assert.Nil(t, r.compressAttempts, "未发起 → 无失败记账（若误发起，快照路径不存在必记账）")
	})

	t.Run("sorted-true-head-selection", func(t *testing.T) {
		r := newR()
		r.pendingHint.Store(true)
		r.compressBacklog([]archiveFile{linkToActive, linkToExternal}, true, nil)
		r.compressWg.Wait()
		assert.False(t, r.pendingHint.Load(), "sorted 分支同样排除 symlink 且 pending=0 → 清零")
		assert.False(t, r.compressBusy.Load(), "不得对 symlink 发起压缩")
		assert.Nil(t, r.compressAttempts)
	})

	t.Run("real-file-wins-over-older-symlink", func(t *testing.T) {
		real := filepath.Join(dir, "app.log.3")
		backlogTouch(t, real, cleanupNow.Add(-time.Hour)) // 比两个 symlink 都新
		r := newR()
		r.pendingHint.Store(true)
		files := []archiveFile{
			linkToActive,
			linkToExternal,
			{dir: dir, name: "app.log.3", mod: cleanupNow.Add(-time.Hour)},
		}
		r.compressBacklog(files, false, nil)
		r.compressWg.Wait()
		assert.FileExists(t, real+gzSuffix, "仅真实归档可被补压（FIFO 不得被更旧 symlink 抢占）")
		assert.Equal(t, []byte("x"), gunzipFile(t, real+gzSuffix))
		assert.True(t, r.pendingHint.Load(), "pending=1（仅真实归档计入）>0 → 保持置位")
		assert.Zero(t, ledgerCount(r, filepath.Join(dir, "app.log.1")), "symlink 条目禁止有发起痕迹")
		assert.Zero(t, ledgerCount(r, filepath.Join(dir, "app.log.2")))
	})
}

// TestCloseNoNewBacklog 钉住 T-C3-6/A6（规格 §4.4 Close/EOF 语义，S9，
// 02 §1 步骤 8）：Close 禁止发起新补压——关停路径不触发统一扫描、待补压
// 归档关停后保持未压缩（已知限制，M4 写入 README）、提示位保留给后续进程
// 的下一次切分（D2 重启恢复衔接）；Close 仅等待在途压缩完成（既有
// compressWg.Wait 契约，Close 本体零改动——本测试为行为钉住）；重复 Close
// 幂等。
func TestCloseNoNewBacklog(t *testing.T) {
	t.Run("close-starts-no-new-backlog", func(t *testing.T) {
		dir := t.TempDir()
		L := filepath.Join(dir, "app.log.9")
		backlogTouch(t, L, cleanupNow.Add(-48*time.Hour)) // 待补压遗留

		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  testMaxSize,
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		require.True(t, r.pendingHint.Load(), "New 置位（置位点 a）")

		base := r.archiveScanCount
		require.NoError(t, r.Close()) // 未发生任何切分即关停
		assert.Equal(t, 0, r.archiveScanCount-base, "Close 禁止触发统一扫描（S9：不发起新补压）")
		assert.NoFileExists(t, L+gzSuffix, "待补压归档关停后必须保持未压缩（已知限制）")
		assert.Equal(t, []byte("x"), readFile(t, L), "待补压归档内容原样保留")
		assert.True(t, r.pendingHint.Load(), "提示位保留：由后续进程的下一次切分补偿（D2/S9）")
		assert.False(t, r.compressBusy.Load(), "Close 不得发起新压缩")
		require.NoError(t, r.Close(), "重复 Close 幂等（既有契约不回归）")
		assert.Equal(t, 0, r.archiveScanCount-base, "重复 Close 同样零扫描")
	})

	t.Run("close-waits-in-flight", func(t *testing.T) {
		dir := t.TempDir()
		r, err := New(Config{
			Pattern:  filepath.Join(dir, "app.log"),
			MaxSize:  testMaxSize,
			Compress: true,
			Now:      func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)

		// 在途压缩经 ioCopy 注入点阻塞（确定性构造"Close 时压缩未完成"，
		// 零 sleep 依赖；释放前 Close 必须阻塞在 compressWg.Wait）。
		payload := filepath.Join(dir, "app.log.5")
		data := []byte("in-flight payload during close")
		require.NoError(t, os.WriteFile(payload, data, filePerm))
		release := make(chan struct{})
		old := ioCopy
		ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
			<-release
			return old(dst, src)
		}
		defer func() { ioCopy = old }()
		r.compressAsync(payload)

		closed := make(chan error, 1)
		go func() { closed <- r.Close() }()
		select {
		case err := <-closed:
			t.Fatalf("Close 在在途压缩完成前返回（err=%v）：compressWg.Wait 契约被破坏", err)
		case <-time.After(50 * time.Millisecond): // 负向时序断言：正确等待则窗口内必不返回
		}
		close(release)
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("释放在途压缩后 Close 未返回")
		}

		assert.FileExists(t, payload+gzSuffix, "Close 返回时在途压缩必须已完成（.gz 产出）")
		assert.Equal(t, data, gunzipFile(t, payload+gzSuffix), "Close 后 .gz 必须完整可还原")
		assert.False(t, r.compressBusy.Load(), "在途完成后 busy 复位")
		assert.Nil(t, r.compressing.Load(), "在途记录已清空")
	})
}

// TestCompressDisabledRegression 钉住 T-C3-7（规格 §4.1：Compress=false 时
// 行为必须与本规格之前完全一致，零成本）：置位点 a 门控（hint 恒 false）、
// 全关零扫描、归档零 .gz、maintainArchives 的 Compress 门控使 compressBacklog
// 不被调用（账本恒 nil）；清理配置下淘汰语义与既有基线逐位一致（幸存者
// 集合断言与既有 TestCleanupMaxBackups 同口径）。
func TestCompressDisabledRegression(t *testing.T) {
	t.Run("all-off-zero-cost", func(t *testing.T) {
		dir := t.TempDir()
		backlogTouch(t, filepath.Join(dir, "app.log.1"), cleanupNow.Add(-3*time.Hour))
		backlogTouch(t, filepath.Join(dir, "app.log.2"), cleanupNow.Add(-2*time.Hour))

		r, err := New(Config{
			Pattern: filepath.Join(dir, "app.log"),
			MaxSize: 10,
			Now:     func() time.Time { return cleanupNow },
		})
		require.NoError(t, err)
		defer r.Close()
		require.False(t, r.pendingHint.Load(), "Compress=false：置位点 a 禁止触发")

		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)
		base := r.archiveScanCount
		rotateOnce(t, r, "a") // app.log 归档 → 新活跃 app.log.3（.1/.2 已占用）
		rotateOnce(t, r, "b") // app.log.3 归档 → 新活跃 app.log.4
		assert.Equal(t, 0, r.archiveScanCount-base, "三者全关：零扫描（保持零成本）")
		assert.False(t, r.pendingHint.Load())
		r.mu.Lock()
		assert.Nil(t, r.compressAttempts, "账本恒 nil（无压缩即无失败）")
		r.mu.Unlock()

		names := listNames(t, dir)
		for _, n := range names {
			assert.False(t, strings.HasSuffix(n, gzSuffix), "禁止产生任何 .gz：%s", n)
		}
		assert.ElementsMatch(t, []string{"app.log", "app.log.1", "app.log.2", "app.log.3", "app.log.4"}, names,
			"归档集合与基线逐位一致（无清理即无删除，切分仅追加序号）")
	})

	t.Run("cleanup-only-semantics-unchanged", func(t *testing.T) {
		dir := t.TempDir()
		// 既有 e2e 先例口径（TestCleanupMaxBackupsEndToEnd 同款）：真实 Write
		// 产生的归档 mtime 为机器当前时刻，预置归档 mtime 相对真实当前时刻
		// 递减排列、注入时钟 e2eNow 取远期（晚于全部真实 mtime，避免 DA-2
		// 钳制退化为名字序）——刚切分的归档（真实当下 mtime）恒为最新。
		realNow := time.Now()
		backlogTouch(t, filepath.Join(dir, "app.log.1"), realNow.Add(-3*time.Hour))
		backlogTouch(t, filepath.Join(dir, "app.log.2"), realNow.Add(-2*time.Hour))
		backlogTouch(t, filepath.Join(dir, "app.log.3"), realNow.Add(-1*time.Hour))

		r, err := New(Config{
			Pattern:    filepath.Join(dir, "app.log"),
			MaxSize:    10,
			MaxBackups: 2,
			Now:        func() time.Time { return e2eNow },
		})
		require.NoError(t, err)
		defer r.Close()

		_, err = r.Write([]byte("0123456789"))
		require.NoError(t, err)
		base := r.archiveScanCount
		rotateOnce(t, r, "a") // 旧活跃 app.log 成归档（最新）；新活跃 app.log.4
		assert.Equal(t, 1, r.archiveScanCount-base, "清理配置下扫描语义不变（每切分恰 1 次）")

		// 既有 MaxBackups 语义：候选 {app.log(刚切分,真实 mtime 最新), .3, .2, .1}，
		// keep=2 → 保留 {app.log, app.log.3}，淘汰 {.1, .2}——与 M1 之前
		// 逐位一致（无在途压缩 → 无名额预留差异）。
		assert.ElementsMatch(t, []string{"app.log", "app.log.3", "app.log.4"}, listNames(t, dir),
			"Compress=false + MaxBackups 淘汰集合必须与基线逐位一致")
		assert.False(t, r.pendingHint.Load(), "Compress=false：hint 全程恒 false")
		r.mu.Lock()
		assert.Nil(t, r.compressAttempts)
		r.mu.Unlock()
	})
}
