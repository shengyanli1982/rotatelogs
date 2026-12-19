package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/shengyanli1982/rotatelogs/internal/rotator"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

// errBoom 是测试注入的哨兵错误（写入/读取失败路径）。
var errBoom = errors.New("boom")

// failingWriter 让每次 Write 都失败，用于 pump 写入错误传播测试。
type failingWriter struct{ err error }

func (f failingWriter) Write(p []byte) (int, error) { return 0, f.err }

// failingReader 让每次 Read 都返回非 EOF 错误，用于 pump 读取错误包装测试。
type failingReader struct{ err error }

func (f failingReader) Read(p []byte) (int, error) { return 0, f.err }

// cancelAfterReader 交付第一块数据后立即 cancel；rest 块不应再被 pump 读取
// （D7：ctx 检查发生在每轮 Read 之前，非阻塞 select-default 形态）。
type cancelAfterReader struct {
	first  []byte
	rest   []byte
	sent   bool
	cancel context.CancelFunc
}

func (c *cancelAfterReader) Read(p []byte) (int, error) {
	if c.sent {
		return copy(p, c.rest), io.EOF
	}
	c.sent = true
	n := copy(p, c.first)
	c.cancel()
	return n, nil
}

// newTestFlagSet 构造仅含业务 flags 的独立 FlagSet（不含 cobra help flag）。
func newTestFlagSet(o *rootOptions) *pflag.FlagSet {
	fs := pflag.NewFlagSet("rotatelogs", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o.registerFlags(fs)
	return fs
}

// TestFlagDefinitions 逐项核对 §3.2 flags 表：名称/短写/类型/默认值，
// 并机器化校验 usage 文案规范（裁定 2：大写开头、完整句加句号）。
func TestFlagDefinitions(t *testing.T) {
	expected := []struct {
		name      string
		shorthand string
		typ       string
		defValue  string
	}{
		{"max-size", "s", "uint", "100"},
		{"byte-align", "", "bool", "true"},
		{"rotation-time", "t", "duration", "24h0m0s"},
		{"max-backups", "b", "int", "0"},
		{"max-age", "a", "int", "0"},
		{"compress", "z", "bool", "false"},
		{"symlink", "l", "string", ""},
		{"verbose", "v", "bool", "false"},
		{"local-time", "", "bool", "false"},
		// M2 新增（C1，规格 §5.1）：长写 --compress-delay、无短写、默认 false。
		{"compress-delay", "", "bool", "false"},
		// M3 新增（C4，规格 §6.1）：长写 --stats-file、无短写、默认空=禁用。
		{"stats-file", "", "string", ""},
	}

	var o rootOptions
	fs := newTestFlagSet(&o)

	count := 0
	fs.VisitAll(func(*pflag.Flag) { count++ })
	require.Len(t, expected, count, "exactly the 9 flags of §3.2 plus --compress-delay (M2) and --stats-file (M3/C4) must be registered")

	for _, e := range expected {
		f := fs.Lookup(e.name)
		require.NotNilf(t, f, "flag --%s must exist", e.name)
		require.Equalf(t, e.shorthand, f.Shorthand, "flag --%s shorthand", e.name)
		require.Equalf(t, e.typ, f.Value.Type(), "flag --%s type", e.name)
		require.Equalf(t, e.defValue, f.DefValue, "flag --%s default value", e.name)

		require.NotEmptyf(t, f.Usage, "flag --%s usage must not be empty", e.name)
		first := rune(f.Usage[0])
		require.Truef(t, unicode.IsUpper(first),
			"flag --%s usage must start uppercase (kubectl conventions), got %q", e.name, f.Usage)
		require.Truef(t, strings.HasSuffix(f.Usage, "."),
			"flag --%s usage must end with a period, got %q", e.name, f.Usage)
	}
}

// TestBuildConfigDefaults 验证默认 flags → Config 映射（runbook Step 4.2）。
func TestBuildConfigDefaults(t *testing.T) {
	var o rootOptions
	fs := newTestFlagSet(&o)
	require.NoError(t, fs.Parse(nil))

	const pattern = "/var/log/app/app-%Y-%m-%d.log"
	cfg := o.buildConfig(pattern)

	require.Equal(t, pattern, cfg.Pattern)
	require.EqualValues(t, 100*bytesPerMB, cfg.MaxSize)
	require.Equal(t, 24*time.Hour, cfg.RotationTime)
	require.Zero(t, cfg.MaxBackups)
	require.Zero(t, cfg.MaxAge)
	require.False(t, cfg.Compress)
	require.Empty(t, cfg.Symlink)
	require.False(t, cfg.Verbose)
	require.False(t, cfg.LocalTime)
	require.False(t, cfg.CompressDelay, "--compress-delay must default to false (zero cost when off)")
	require.Empty(t, cfg.StatsFile, "--stats-file 默认空=禁用（C4 关闭态零成本，规格 §6.1）")
	require.Nil(t, cfg.Now, "production config must not inject a test clock")
}

// TestBuildConfigAllFlags 验证全部 flags 显式设置后的映射与 MB→bytes 精确换算。
func TestBuildConfigAllFlags(t *testing.T) {
	var o rootOptions
	fs := newTestFlagSet(&o)
	require.NoError(t, fs.Parse([]string{
		"-s", "200",
		"-t", "12h",
		"-b", "30",
		"-a", "7",
		"-z",
		"-l", "/var/log/app/current.log",
		"-v",
		"--local-time",
	}))

	cfg := o.buildConfig("app-%Y%m%d.log")

	require.EqualValues(t, int64(200)*1024*1024, cfg.MaxSize, "MB→bytes conversion must be exact")
	require.Equal(t, 12*time.Hour, cfg.RotationTime)
	require.Equal(t, 30, cfg.MaxBackups)
	require.Equal(t, 7, cfg.MaxAge)
	require.True(t, cfg.Compress)
	require.Equal(t, "/var/log/app/current.log", cfg.Symlink)
	require.True(t, cfg.Verbose)
	require.True(t, cfg.LocalTime)
}

// TestCompressDelayFlagRegistration 钉住 --compress-delay 旗标注册契约
// （C1/T-C1-5，规格 §5.1）：长写存在、bool、默认 false、**无短写**（禁止
// 新增短写，避免与既有 -s/-t/-b/-a/-z/-l/-v 冲突面扩大）；usage 含
// "requires --compress" 提示与"最新归档保持未压缩"语义；解析置位并经
// buildConfig 透传 Config.CompressDelay；默认解析映射 false（关闭态零成本）。
func TestCompressDelayFlagRegistration(t *testing.T) {
	var o rootOptions
	fs := newTestFlagSet(&o)
	require.NoError(t, fs.Parse(nil))

	f := fs.Lookup("compress-delay")
	require.NotNil(t, f, "flag --compress-delay must be registered")
	require.Empty(t, f.Shorthand, "规格 §5.1：--compress-delay 禁止短写")
	require.Equal(t, "bool", f.Value.Type())
	require.Equal(t, "false", f.DefValue, "--compress-delay 默认必须为 false（opt-in）")
	require.False(t, o.compressDelay)
	require.Contains(t, f.Usage, "requires --compress",
		"usage 必须提示 --compress 依赖（M8）")
	require.Contains(t, f.Usage, "uncompressed",
		"usage 必须表达最新归档保持未压缩语义")

	require.False(t, o.buildConfig("app.log").CompressDelay,
		"默认解析必须映射 Config.CompressDelay=false")

	var o2 rootOptions
	fs2 := newTestFlagSet(&o2)
	require.NoError(t, fs2.Parse([]string{"--compress-delay"}))
	require.True(t, o2.compressDelay)
	require.True(t, o2.buildConfig("app.log").CompressDelay,
		"--compress-delay 必须透传 Config.CompressDelay=true")

	// --compress-delay=false 显式关闭通道（bool 旗标既有语义）。
	var o3 rootOptions
	fs3 := newTestFlagSet(&o3)
	require.NoError(t, fs3.Parse([]string{"--compress-delay=false"}))
	require.False(t, o3.compressDelay)
}

// TestCompressDelayValidation 钉住 T-C1-5/A11 的 execute 级契约（规格
// §5.1 M8）：--compress-delay 无 --compress → exit(1)、stderr 恰一行、
// MsgPrefix 恰一次、消息为规格钉住的 "--compress-delay requires
// --compress" 字面（经 ErrInvalidConfig 统一包装，与 M1–M7 同款出口）；
// --compress --compress-delay 合法组合端到端通过（exit 0、stderr 零输出）。
// 禁止隐式开启 --compress（S1）：违规组合必须拒绝而非静默修正。
func TestCompressDelayValidation(t *testing.T) {
	t.Run("delay-without-compress-exits-startup", func(t *testing.T) {
		var stderr bytes.Buffer
		pattern := filepath.Join(t.TempDir(), "app-%Y%m%d.log")
		code := execute(strings.NewReader("x"), &stderr, []string{"--compress-delay", pattern})

		require.Equal(t, exitStartup, code)
		requireStderrLines(t, stderr.String(), 1)
		line := stderr.String()
		require.Contains(t, line, "--compress-delay requires --compress",
			"stderr must carry the spec §5.1 pinned message literal")
		require.Equal(t, 1, strings.Count(line, rotator.MsgPrefix),
			"prefix must appear exactly once")
		require.Contains(t, line, "rotatelogs: invalid configuration",
			"M8 must surface through the ErrInvalidConfig wrapper (same channel as M1-M7)")
	})

	t.Run("delay-without-compress-creates-no-file", func(t *testing.T) {
		dir := t.TempDir()
		var stderr bytes.Buffer
		code := execute(strings.NewReader("x"), &stderr,
			[]string{"--compress-delay", filepath.Join(dir, "app.log")})
		require.Equal(t, exitStartup, code)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "M8 must reject before any file is created")
	})

	t.Run("compress-plus-delay-is-legal", func(t *testing.T) {
		dir := t.TempDir()
		pattern := filepath.Join(dir, "app-%Y%m%d.log")
		const input = "delayed compression data\n"

		var stderr bytes.Buffer
		code := execute(strings.NewReader(input), &stderr,
			[]string{"--compress", "--compress-delay", pattern})

		require.Equal(t, 0, code)
		require.Empty(t, stderr.String(), "legal combination must not warn")
		name := filepath.Join(dir, time.Now().UTC().Format("app-20060102.log"))
		content, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, input, string(content), "session must deliver every byte")
	})
}

// TestStatsFileFlagRegistration 钉住 --stats-file 旗标注册契约（C4/T-C4-5，
// 规格 §6.1）：长写存在、string、默认 ""（空=禁用，关闭态零成本）、**无短
// 写**；usage 标注 Experimental（§6.7 契约级别的旗标面提示）；解析置位并经
// buildConfig 透传 Config.StatsFile；既有 10 旗标零改动（TestFlagDefinitions
// 全表钉住）。
func TestStatsFileFlagRegistration(t *testing.T) {
	var o rootOptions
	fs := newTestFlagSet(&o)
	require.NoError(t, fs.Parse(nil))

	f := fs.Lookup("stats-file")
	require.NotNil(t, f, "flag --stats-file must be registered")
	require.Empty(t, f.Shorthand, "规格 §6.1：--stats-file 无短写")
	require.Equal(t, "string", f.Value.Type())
	require.Equal(t, "", f.DefValue, "--stats-file 默认必须为空（空=禁用）")
	require.Empty(t, o.statsFile)
	require.Contains(t, f.Usage, "Experimental",
		"usage 必须标注 Experimental（规格 §6.7 实验性契约级别）")

	require.Empty(t, o.buildConfig("app.log").StatsFile,
		"默认解析必须映射 Config.StatsFile=\"\"（禁用）")

	var o2 rootOptions
	fs2 := newTestFlagSet(&o2)
	stats := filepath.Join(t.TempDir(), "stats.json")
	require.NoError(t, fs2.Parse([]string{"--stats-file", stats}))
	require.Equal(t, stats, o2.statsFile)
	require.Equal(t, stats, o2.buildConfig("app.log").StatsFile,
		"--stats-file 必须透传 Config.StatsFile")
}

// TestStatsFileValidationExecute 钉住 T-C4-5/A18 的 execute 级契约（规格
// §6.1 M9a/M9b）：违规 → exit(1)、stderr 恰一行、MsgPrefix 恰一次、经
// ErrInvalidConfig 统一包装（与 M1–M8 同款出口）、拒绝先于任何文件创建；
// 合法 --stats-file 端到端 exit 0、stderr 零输出，且首事件前 stats 文件
// 不存在（规格 §6.2：禁止启动写，消费者必须容忍文件缺失）。
func TestStatsFileValidationExecute(t *testing.T) {
	t.Run("m9b-collision-exits-startup", func(t *testing.T) {
		dir := t.TempDir()
		var stderr bytes.Buffer
		pattern := filepath.Join(dir, "app-%Y%m%d.log")
		stats := filepath.Join(dir, "app-20260102.log") // 命中基名基础变体
		code := execute(strings.NewReader("x"), &stderr,
			[]string{"--stats-file", stats, pattern})

		require.Equal(t, exitStartup, code)
		requireStderrLines(t, stderr.String(), 1)
		line := stderr.String()
		require.Contains(t, line, "rotatelogs: invalid configuration",
			"M9b must surface through the ErrInvalidConfig wrapper (same channel as M1-M8)")
		require.Equal(t, 1, strings.Count(line, rotator.MsgPrefix),
			"prefix must appear exactly once")
		require.Contains(t, line, stats, "message must quote the offending stats path")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "M9b must reject before any file is created")
	})

	t.Run("m9a-collision-exits-startup", func(t *testing.T) {
		// 归因纯化：stats==日志路径恒先被 M9b 拦截（渲染名命中自身 glob），
		// M9a 独有判定面 = symlink 槽位碰撞（库层矩阵见 stats_test.go）。
		dir := t.TempDir()
		var stderr bytes.Buffer
		pattern := filepath.Join(dir, "app-%Y%m%d.log")
		link := filepath.Join(dir, "current.log")
		code := execute(strings.NewReader("x"), &stderr,
			[]string{"--symlink", link, "--stats-file", link, pattern})

		require.Equal(t, exitStartup, code)
		requireStderrLines(t, stderr.String(), 1)
		line := stderr.String()
		require.Contains(t, line, "rotatelogs: invalid configuration")
		require.Equal(t, 1, strings.Count(line, rotator.MsgPrefix))
		require.Contains(t, line, "symlink", "message must name the collided symlink slot")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "M9a must reject before any file is created")
	})

	t.Run("legal-stats-file-exits-zero-no-startup-write", func(t *testing.T) {
		dir := t.TempDir()
		var stderr bytes.Buffer
		pattern := filepath.Join(dir, "app-%Y%m%d.log")
		stats := filepath.Join(dir, "stats.json")
		code := execute(strings.NewReader("hello\n"), &stderr,
			[]string{"--stats-file", stats, pattern})

		require.Equal(t, 0, code)
		require.Empty(t, stderr.String(), "legal --stats-file must not warn")
		require.NoFileExists(t, stats,
			"首事件前 stats 文件必须不存在（规格 §6.2：无启动写；本会话无切分/压缩事件）")
		require.NoFileExists(t, stats+".tmp")
	})
}

// TestPumpDeliversAllBytesAndStopsAtEOF 验证数据透传字节一致（跨多轮 Read，
// 68KiB > readBufferSize=64KiB）且 EOF 正常返回 nil（§4.1 原封不动、§4.7）。
func TestPumpDeliversAllBytesAndStopsAtEOF(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef\n"), 4096) // 69632 bytes
	require.Greater(t, len(data), readBufferSize, "payload must span multiple reads")

	var got bytes.Buffer
	require.NoError(t, pump(context.Background(), bytes.NewReader(data), &got))
	require.Equal(t, data, got.Bytes(), "pump must deliver every byte unmodified and in order")
}

// TestPumpWritesThroughRealRotator 用真实 rotator（TempDir，不 mock 文件系统）
// 验证 pump → Rotator.Write → 文件内容端到端一致（runbook Step 4.2 用例）。
func TestPumpWritesThroughRealRotator(t *testing.T) {
	dir := t.TempDir()
	pattern := filepath.Join(dir, "app-%Y%m%d.log")
	r, err := rotator.New(rotator.Config{Pattern: pattern, MaxSize: bytesPerMB})
	require.NoError(t, err)

	data := bytes.Repeat([]byte("line\n"), 2000) // 10000 bytes
	require.NoError(t, pump(context.Background(), bytes.NewReader(data), r))
	require.NoError(t, r.Close())

	name := filepath.Join(dir, time.Now().UTC().Format("app-20060102.log"))
	content, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, data, content)
}

// TestPumpPropagatesWriteError 验证写入错误原样向上传播（不吞、不重试）。
func TestPumpPropagatesWriteError(t *testing.T) {
	err := pump(context.Background(), strings.NewReader("data"), failingWriter{errBoom})
	require.ErrorIs(t, err, errBoom)
}

// TestPumpWrapsReadError 验证非 EOF 读取错误被包装为带前缀的单行错误，
// 且底层错误可经 errors.Is 判别（运行期 → exit 2 的映射入口）。
func TestPumpWrapsReadError(t *testing.T) {
	var got bytes.Buffer
	err := pump(context.Background(), failingReader{errBoom}, &got)
	require.ErrorIs(t, err, errBoom)
	require.ErrorContains(t, err, "rotatelogs: read stdin")
	require.Empty(t, got.Bytes())
}

// wrappedEOFReader 交付一块数据后返回包装过的 io.EOF（P2-2：pump 签名接受
// 任意 io.Reader，注入层返回 wrapped EOF 时不得误判为运行时错误）。
type wrappedEOFReader struct{ delivered bool }

func (r *wrappedEOFReader) Read(p []byte) (int, error) {
	if r.delivered {
		return 0, fmt.Errorf("upstream: %w", io.EOF)
	}
	r.delivered = true
	return copy(p, "data"), nil
}

// TestPumpTreatsWrappedEOFAsGracefulEnd 验证 pump 以 errors.Is 判别 EOF：
// wrapped io.EOF 同样优雅结束（返回 nil、exit 0 语义），而非包装成
// "read stdin" 运行期错误（exit 2）。
func TestPumpTreatsWrappedEOFAsGracefulEnd(t *testing.T) {
	var got bytes.Buffer
	err := pump(context.Background(), &wrappedEOFReader{}, &got)
	require.NoError(t, err, "wrapped io.EOF must end the pump gracefully")
	require.Equal(t, "data", got.String())
}

// TestPumpReturnsNilOnContextCancel 验证已 cancel 的 ctx → 立即返回 nil 不写入。
func TestPumpReturnsNilOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var got bytes.Buffer
	require.NoError(t, pump(ctx, strings.NewReader("data"), &got))
	require.Empty(t, got.Bytes())
}

// TestPumpStopsOnCancelBetweenReads 验证两轮 Read 之间的 ctx 检查生效：
// 第一块交付后 cancel，第二块必须被丢弃（D7 select-default 形态的行为面）。
func TestPumpStopsOnCancelBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r := &cancelAfterReader{first: []byte("first"), rest: []byte("MUST-NOT-APPEAR"), cancel: cancel}
	var got bytes.Buffer
	require.NoError(t, pump(ctx, r, &got))
	require.Equal(t, []byte("first"), got.Bytes())
}

// TestPumpEmptyInput 验证空输入（立即 EOF）→ 返回 nil、零写入。
func TestPumpEmptyInput(t *testing.T) {
	var got bytes.Buffer
	require.NoError(t, pump(context.Background(), bytes.NewReader(nil), &got))
	require.Empty(t, got.Bytes())
}
