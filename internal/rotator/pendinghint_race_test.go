package rotator

// pendinghint_race_test.go —— P2-2 交错竞态窗口测试（审计 2026-12-19 §3.2）。
//
// 钉住缺陷：pendingHint 唯一清零点（compressBacklog 步骤 ③）与压缩
// goroutine 失败置位（noteCompressFailure，置位点 c）存在交错窗口——
// hint.Store(true) 完成后 goroutine 还需走完 defer 链（dst.Close、src.Close
// 两个 syscall）才到 compressing.Store(nil)（compress.go 注册序
// L97/L99/L100/L101/L121/L125 → LIFO 执行序：dst.Close → src.Close →
// recover → compressing.Store(nil) → compressBusy.Store(false) →
// dispatchStatsCompressDone）。此 µs 级窗口内轮 N+1 持 mu 扫描：rec 非
// nil → 失败源 X 被在途排除 → pending 低估为 0 → 旧清零条件（仅
// pending==0 ∧ !scanFailed）覆盖刚完成的置位 → C3 补偿事件丢失（仅
// --compress 无清理的门控下，X 在下一个置位事件到来前永不被扫描补偿）。
//
// 修复（cleanup.go 唯一清零点）：追加 !compressBusy.Load() 门控——
// busy 的 defer（compress.go:99）注册早于 compressing 的 defer（:100），
// LIFO 下晚执行：busy=false 蕴含 compressing 已清、失败源已入扫描集，
// 此时清零安全；busy=true 期间跳过清零为保守方向（hint 多保留一轮仅
// 多一次扫描，无副作用）。
//
// 测试纪律：确定性白盒——直接构造窗口状态快照（busy/compressing/hint
// 三个 atomic 直 Store），无需真实 goroutine 交错（既有 94 处 pendingHint
// 断言全部串行白盒、零交错覆盖，本测试补此缺口）；真实文件系统 +
// ioCopy 注入点（同包串行纪律），双平台真绿禁 Skip。busy=false 且
// pending==0 且 scanFailed=false 的正常清零回归不重写：由
// TestPendingHintNotClearedOnScanFailure 自愈闭环对照面（目录恢复后
// 扫描成功确认 pending=0 → 正常清零）与 TestBacklogConvergence 收官轮
// 既有覆盖，此处仅引用。

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestPendingHintNotClearedInCompressExitWindow 构造竞态窗口状态快照钉住
// busy 门控（P2-2 修复回归，确定性白盒五步）：
//
//	a. 仅 --compress 无清理窄配置（MaxBackups=0/MaxAge=0——pendingHint
//	   门控扫描的唯一生效形态），失败源 X 预置于磁盘 + 账本记账（模拟
//	   noteCompressFailure 的 mu 内记账段已完成）；
//	b. 窗口快照：busy=true + compressing={X, X.gz} + hint=true（模拟
//	   goroutine 置位完成后、defer 链未执行）；
//	c. 轮 1：maintainArchives → X 被 rec 在途排除 → pending 低估 0，
//	   busy 门控必须阻止清零（修复前 hint 在此处被覆盖为 false，
//	   补偿事件丢失）；
//	d. 模拟 goroutine defer 链走完退出：compressing 清空、busy 复位
//	   （真实时序 compressing.Store(nil) 先于 compressBusy.Store(false)）；
//	e. 轮 2：X 正常入扫描集成为 pending 候选并被发起补压（ioCopy 注入
//	   失败 → 记账 X:2 留痕——"X 被发起"即"入集"的确定性证据，双平台
//	   同路径，成功路径的 Windows src Remove 句柄债不参与）。
func TestPendingHintNotClearedInCompressExitWindow(t *testing.T) {
	dir := t.TempDir()
	x := filepath.Join(dir, "app.log.1") // 竞态窗口中的失败源 X
	backlogTouch(t, x, cleanupNow.Add(-time.Hour))
	active := filepath.Join(dir, "app.log")
	backlogTouch(t, active, cleanupNow)

	r := &Rotator{cfg: Config{
		Pattern:  filepath.Join(dir, "app.log"),
		Compress: true, // MaxBackups=0/MaxAge=0：仅 --compress 无清理（窄配置面）
		Now:      func() time.Time { return cleanupNow },
	}, path: active}
	// 模拟窗口前 goroutine 已完成 noteCompressFailure 的记账段（X:1，
	// 竞态时序中账本记账先于 hint 置位完成）。
	r.compressAttempts = map[archiveKey]int{
		{dir: filepath.Dir(x), name: filepath.Base(x)}: 1,
	}

	// b. 竞态窗口快照：置位完成（hint=true）但 defer 链未走完
	//（compressing 非 nil、busy=true——dst.Close/src.Close 尚未执行）。
	r.compressBusy.Store(true)
	r.compressing.Store(&compressRecord{
		src: filepath.Clean(x),
		gz:  filepath.Clean(x + gzSuffix),
	})
	r.pendingHint.Store(true)

	// c. 轮 1（窗口内扫描）：X 被 rec 在途排除 → pending 低估为 0，
	// busy 门控必须阻止清零（修复前：hint 被覆盖为 false，C3 补偿
	// 事件丢失）。
	r.maintainArchives()
	assert.True(t, r.pendingHint.Load(),
		"竞态窗口内（置位完成、busy=true、失败源仍被在途排除）pending 低估 0 不得清零 pendingHint（P2-2）")
	assert.True(t, r.compressBusy.Load(), "轮 1 无候选发起，busy 保持窗口快照值")
	assert.NotNil(t, r.compressing.Load(), "轮 1 无发起，在途记录保持（模拟 goroutine defer 链未走完）")

	// d. 模拟 goroutine defer 链走完退出（LIFO：compressing 清空先于
	// busy 复位——两步均为原子 Store，白盒按最终态归一）。
	r.compressing.Store(nil)
	r.compressBusy.Store(false)

	// e. 轮 2：X 不再被在途排除 → 正常入扫描集成为 pending 候选并被
	// 发起补压；ioCopy 注入失败使"X 被发起"以账本 X:2 留痕（确定性
	// 证据）。defer 恢复防断言中断留下脏注入（同包串行纪律）。
	old := ioCopy
	ioCopy = func(dst io.Writer, src io.Reader) (int64, error) {
		return 0, errInjectedCompress
	}
	defer func() { ioCopy = old }()

	r.maintainArchives()
	r.compressWg.Wait()

	assert.Equal(t, 2, ledgerCount(r, x),
		"轮 2 失败源 X 必须入扫描集成为 pending 候选并被发起补压（窗口补偿闭环：1（窗口前）+1（轮 2））")
	assert.True(t, r.pendingHint.Load(),
		"轮 2 pending=1>0 保持置位（补压失败后经置位点 c 再置位）")
	assert.False(t, r.compressBusy.Load(), "goroutine 退出后 busy 复位")
	assert.Nil(t, r.compressing.Load(), "goroutine 退出后在途记录清空")
	assert.NoFileExists(t, x+gzSuffix, "失败产物必须被清理，无半成品 .gz")
}
