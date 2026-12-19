#!/usr/bin/env bash
# gate-5 双层性能门禁（M4 新增；05 §5.3，性能契约 01 G1–G4，审计预算 G7/H10）：
#
# 第一层 allocs 硬断言（跨平台语义，确定性指标；01 §3-1：allocs/B 由代码结构
# 与逃逸分析决定，与 OS/CPU 无关，审计 §0.1 实证 windows/darwin 逐位一致）：
#   - BenchmarkWrite 四子基准 + BenchmarkWriteWithStats：allocs/op 与 B/op
#     均 = 0（01 G1："Write 热路径 0-alloc 契约不因 C4 改变"）；
#   - BenchmarkStatsSnapshot/Disabled：allocs/op = B/op = 0（01 G3 三零之
#     0 分配载体，V8 同口径）；
#   - 白盒显式轮：TestPendingHint|TestAttemptLedger|TestStatsDisabled 全 PASS
#     （账本条目上界 T-C3-4 / 三零 T-C4-4 / 健康态免扫描 T-C3-8 随单测执行）。
#
# 第二层 ns 相对阈值（仅同机 runner；文件系统轮 Unix-only；01 §5 P9：禁止
# 绝对 ns 跨平台断言、禁止跨 runner 对比结论）：
#   - 前置 A/A 双跑（同配置两次）：逐指标中位相对差的最大值 = 噪声地板，
#     必须 < 5%，否则 FAIL（环境噪声超标，A/B 结论不可信，01 §3-3）。
#   - Write ns/op 中位回归 ≤5%（01 G1）：Old = BenchmarkWrite/100B-FixedClock
#     vs New = BenchmarkWriteWithStats，-count=5 同进程取各自中位。配对依据：
#     两侧注入时钟/负载/守卫配置逐位同构（100B + MaxSize 100MB + 24h +
#     benchFixedNow），唯一差异 = StatsFile——隔离 C4 在 Write 热路径的增量；
#     WriteWithStats 基准注释明言"本基准不内置 A/B harness，ns 对
#     BenchmarkWrite 基线同进程 A/B 中位回归 ≤5% 属 gate-5 第二层"。
#   - Healthy rotate Δns ≤5ns（01 G2，draft-2 Q2/S17 精确化）：
#     BenchmarkRotateAB/Bare——runABAlternating 同进程紧邻交替配对 harness
#     （old = c3b32ba 冻结 rotateLegacy vs new = 当前 rotate，101 配对样本/
#     次），-benchtime=1x -count=5 取 5 次中位的中位。禁止用框架 -count 序
#     输出（Old×N→New×N 连续段）冒充交错配对——本项即交错配对权威载体。
#   - StatsSnapshot/Enabled ≤25 allocs/事件（01 G4，v1 json.Marshal 口径
#     复核，-count=5 中位）。
#   - StatsSnapshot/LockedSection ns/op ≤ 1000（01 G4：锁内值拷贝段 ≤1µs
#     同机上界；纯内存轮，-count=5 中位）。
#
# 与 05 §5.3 原文的一处刻意偏差（实测驱动，gate-2 头注偏差注记同款先例）：
# §5.3 第一层用合并过滤器 'BenchmarkWrite$|BenchmarkWriteWithStats|BenchmarkStatsSnapshot/Disabled'，
# Windows 探针（go1.26.11，2026-12-19，-benchtime=1x）曾见 BenchmarkWriteWithStats
# 结果行缺失，一度归因"合并过滤器按 / 拆两段静默过滤叶子基准"——评审对照探针
# 已证伪：缺行真因 = benchSkipWindowsFS 在 Windows 对该基准静默 b.Skip（无 -v
# 即无任何输出行），与过滤器拆分无关。拆分两条单义 -bench 命令
# （'BenchmarkWrite$|BenchmarkWriteWithStats$' 单段正则 +
# 'BenchmarkStatsSnapshot/Disabled' 两段精确名）与"结果行数下限"断言保留为
# 防御性加固（防过滤未命中/平台意外 Skip 的静默失测），断言面与 §5.3 完全一致。
#
# 输出纪律：逐基准 Old/New 中位数+区间、回归百分比、A/A 噪声地板值全部写入
# 证据行并汇总进 GATE5 PASS 单行结论（准出证据）；任一断言失败输出单行
# GATE5 FAIL + 详情并 exit 1（对齐既有 gate-1~4 输出格式与退出码语义）。

set -euo pipefail
export LC_ALL=C

GATE_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$GATE_DIR/../.." && pwd)"
PKG=./internal/rotator

T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT

COUNT=5              # -count≥5（05 §5.3：取中位数+区间）
NOISE_MAX=5          # A/A 噪声地板上界 %（≥ 此值 → 第二层结论不可信，FAIL）
WRITE_REG_MAX=5      # Write ns/op 中位回归上界 %（01 G1）
ROTATE_DNS_MAX=5     # Healthy rotate Δns 上界（01 G2，Q2/S17：一次 atomic.Bool.Load + 分支）
STATS_ALLOCS_MAX=25  # StatsSnapshot/Enabled allocs/事件上界（01 G4，v1 json.Marshal）
LOCKED_NS_MAX=1000   # 锁内段同机上界 ns（01 G4：≤1µs）

# go_bench 运行 go test 并将完整输出落盘：$1=结果文件，其余=go test 参数。
# exit ≠ 0 → GATE5 FAIL + 全量输出转 stderr 后 exit 1。
go_bench() {
	local out="$1"
	shift
	if ! (cd "$REPO_ROOT" && go test "$PKG" "$@") > "$out" 2>&1; then
		echo "GATE5 FAIL: go test $PKG $* 退出非 0" >&2
		cat "$out" >&2
		exit 1
	fi
}

# stats_of 从基准结果文件提取指定基准某指标列的中位数/最小/最大/样本数：
#	$1=结果文件  $2=基准全名（不含 -GOMAXPROCS 后缀，如 BenchmarkRotateAB/Bare）
#	$3=指标列名（如 ns/op、allocs/op、old-ns/op——go test 输出中数值位于列名前一字段）
# 输出 "median min max n"（中位 = 排序后第 (n+1)/2 个样本，count=5 取第 3）；
# 无任何结果行时 exit 2（调用方经 must_stats 转为 GATE5 FAIL——防 -bench
# 过滤未命中或平台 Skip 导致静默失测）。
stats_of() {
	awk -v want="$2" -v fld="$3" '
		substr($1, 1, length(want)) == want && substr($1, length(want) + 1, 1) == "-" {
			for (i = 2; i <= NF; i++) {
				if ($i == fld) { vals[++n] = $(i - 1) + 0; break }
			}
		}
		END {
			if (n == 0) exit 2
			for (i = 2; i <= n; i++) { # 插入排序（n = COUNT 量级，足够）
				v = vals[i]
				j = i - 1
				while (j >= 1 && vals[j] > v) { vals[j + 1] = vals[j]; j-- }
				vals[j + 1] = v
			}
			printf "%.4f %.4f %.4f %d\n", vals[int((n + 1) / 2)], vals[1], vals[n], n
		}' "$1"
}

# must_stats 包装 stats_of：结果行缺失 → GATE5 FAIL（含全量输出便于定位）。
must_stats() {
	local s
	if ! s=$(stats_of "$1" "$2" "$3"); then
		echo "GATE5 FAIL: 结果文件缺少 $2 的 [$3] 结果行（平台 Skip 或 -bench 过滤未命中？）" >&2
		cat "$1" >&2
		exit 1
	fi
	printf '%s\n' "$s"
}

# fcmp 浮点比较：fcmp A op B，成立 exit 0（bash 无原生浮点比较，统一经 awk）。
fcmp() {
	awk -v a="$1" -v op="$2" -v b="$3" 'BEGIN {
		if (op == "<=") exit !(a <= b)
		if (op == "<") exit !(a < b)
		if (op == ">") exit !(a > b)
		exit 1
	}'
}

# pct_delta 输出 b 相对 a 的带符号百分比（%.2f）——回归百分比口径。
pct_delta() {
	awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f", (b - a) / a * 100 }'
}

# abs_pct 输出 a、b 间相对差绝对值百分比（%.2f）——A/A 噪声地板口径。
abs_pct() {
	awk -v a="$1" -v b="$2" 'BEGIN { d = (b - a) / a * 100; if (d < 0) d = -d; printf "%.2f", d }'
}

# t1_zero_allocs 第一层硬断言：结果文件中每条基准结果行 allocs/op 与 B/op
# 必须均为 0，且结果行数 ≥ 下限（防过滤未命中静默失测）。失败详情走 stdout
# （调用方捕获后转 stderr）。$1=结果文件  $2=最少结果行数。
t1_zero_allocs() {
	awk -v minlines="$2" '
		/^Benchmark/ && $2 + 0 > 0 {
			lines++
			a = ""; b = ""
			for (i = 3; i <= NF; i++) {
				if ($i == "allocs/op") a = $(i - 1) + 0
				if ($i == "B/op") b = $(i - 1) + 0
			}
			if (a == "" || b == "") { printf "%s 缺少 allocs/op 或 B/op 列（-benchmem 未生效？）\n", $1; bad = 1 }
			else if (a != 0 || b != 0) { printf "%s allocs/op=%s B/op=%s（硬断言要求均 = 0，01 G1/G3）\n", $1, a, b; bad = 1 }
		}
		END {
			if (lines + 0 < minlines + 0) { printf "结果行数 %d < %d（-bench 过滤未命中致静默失测？）\n", lines + 0, minlines + 0; bad = 1 }
			exit bad
		}' "$1"
}

# ===========================================================================
# 第一层：allocs 硬断言（跨平台确定性指标）
# ===========================================================================
echo "gate-5 层1: allocs/B 硬断言（Write 族 + WriteWithStats + StatsSnapshot/Disabled）+ 白盒显式轮 …"

# 1a. Write 族四子基准 + WriteWithStats（单段正则，见头注偏差注记；
#     -count=1 为 §5.3 钉死口径——allocs/B 确定性指标无需多轮中位）
go_bench "$T/t1-write.txt" -bench 'BenchmarkWrite$|BenchmarkWriteWithStats$' -benchmem -run '^$' -count=1
# Unix（gate-5 执行平台）应产出 5 条结果行：Write 4 子基准 + WriteWithStats
if ! diag=$(t1_zero_allocs "$T/t1-write.txt" 5); then
	echo "GATE5 FAIL: 层1 Write 族 allocs 硬断言未过" >&2
	printf '%s\n' "$diag" >&2
	cat "$T/t1-write.txt" >&2
	exit 1
fi
# 1b. StatsSnapshot/Disabled（G3 三零之 0 分配载体，V8 同款精确两段过滤）
go_bench "$T/t1-disabled.txt" -bench 'BenchmarkStatsSnapshot/Disabled' -benchmem -run '^$' -count=1
if ! diag=$(t1_zero_allocs "$T/t1-disabled.txt" 1); then
	echo "GATE5 FAIL: 层1 StatsSnapshot/Disabled allocs 硬断言未过" >&2
	printf '%s\n' "$diag" >&2
	cat "$T/t1-disabled.txt" >&2
	exit 1
fi
grep -h '^Benchmark' "$T/t1-write.txt" "$T/t1-disabled.txt" | sed 's/^/  /'

# 1c. 白盒显式轮（账本条目上界 T-C3-4 / 三零 T-C4-4 / 健康态免扫描 T-C3-8）
go_bench "$T/t1-whitebox.txt" -run 'TestPendingHint|TestAttemptLedger|TestStatsDisabled' -count=1
grep -q '^ok' "$T/t1-whitebox.txt" || {
	echo "GATE5 FAIL: 白盒轮未输出 ok（TestPendingHint|TestAttemptLedger|TestStatsDisabled）" >&2
	cat "$T/t1-whitebox.txt" >&2
	exit 1
}
# -run 未命中任何测试时 go test 同样 exit 0（"ok ... [no tests to run]"）——显式拦截
if grep -q 'no tests to run' "$T/t1-whitebox.txt"; then
	echo "GATE5 FAIL: 白盒轮 -run 过滤器未命中任何测试（测试改名？静默失测）" >&2
	cat "$T/t1-whitebox.txt" >&2
	exit 1
fi
echo "  [层1] allocs/op = B/op = 0 全过（Write×4 + WriteWithStats + StatsSnapshot/Disabled）；白盒轮 PASS"

# ===========================================================================
# 第二层：ns 相对阈值（仅同机 runner；文件系统轮 Unix-only）
# ===========================================================================
echo "gate-5 层2: A/A 噪声地板前置（同配置双跑）→ A/B 相对阈值断言 …"

WRITE_BENCH='BenchmarkWrite$|BenchmarkWriteWithStats$'
ROTATE_BENCH='BenchmarkRotateAB$'

# A/A 前置：同配置双跑（run1/run2）。A/B 断言取 run2 中位（run1 仅作噪声
# 地板对照），两跑中位逐指标记录进证据行。
go_bench "$T/aa1-write.txt" -bench "$WRITE_BENCH" -benchmem -run '^$' -count="$COUNT"
go_bench "$T/aa2-write.txt" -bench "$WRITE_BENCH" -benchmem -run '^$' -count="$COUNT"
go_bench "$T/aa1-rotate.txt" -bench "$ROTATE_BENCH" -benchmem -benchtime=1x -run '^$' -count="$COUNT"
go_bench "$T/aa2-rotate.txt" -bench "$ROTATE_BENCH" -benchmem -benchtime=1x -run '^$' -count="$COUNT"

# 噪声地板 = 各核心指标 run1/run2 中位相对差的最大值（%）
aa_floor="0"
AA_DETAIL=""
aa_eval() { # $1=指标标签 $2=run1 文件 $3=run2 文件 $4=基准名 $5=指标列
	local s1 s2 m1 m2 d
	s1=$(must_stats "$2" "$4" "$5")
	s2=$(must_stats "$3" "$4" "$5")
	m1=${s1%% *}
	m2=${s2%% *}
	d=$(abs_pct "$m1" "$m2")
	echo "  [A/A] $1: run1 中位=$m1 run2 中位=$m2 相对差=${d}%"
	if fcmp "$d" ">" "$aa_floor"; then aa_floor="$d"; fi
	AA_DETAIL="${AA_DETAIL}${AA_DETAIL:+, }${1}:${d}%"
}
aa_eval "Write/100B-FixedClock ns/op" "$T/aa1-write.txt" "$T/aa2-write.txt" "BenchmarkWrite/100B-FixedClock" "ns/op"
aa_eval "WriteWithStats ns/op" "$T/aa1-write.txt" "$T/aa2-write.txt" "BenchmarkWriteWithStats" "ns/op"
aa_eval "RotateAB/Bare old-ns/op" "$T/aa1-rotate.txt" "$T/aa2-rotate.txt" "BenchmarkRotateAB/Bare" "old-ns/op"
aa_eval "RotateAB/Bare new-ns/op" "$T/aa1-rotate.txt" "$T/aa2-rotate.txt" "BenchmarkRotateAB/Bare" "new-ns/op"

echo "  [A/A] 噪声地板 = ${aa_floor}%（各项: ${AA_DETAIL}；上限 < ${NOISE_MAX}%）"
if ! fcmp "$aa_floor" "<" "$NOISE_MAX"; then
	echo "GATE5 FAIL: A/A 噪声地板 ${aa_floor}% ≥ ${NOISE_MAX}%——环境噪声超标，第二层 A/B 结论不可信（01 §3-3）" >&2
	exit 1
fi

# ---- A/B ①：Write 热路径中位回归 ≤5%（01 G1；run2 中位为断言口径）----
w_old=$(must_stats "$T/aa2-write.txt" "BenchmarkWrite/100B-FixedClock" "ns/op")
w_new=$(must_stats "$T/aa2-write.txt" "BenchmarkWriteWithStats" "ns/op")
read -r wo_med wo_min wo_max wo_n <<< "$w_old"
read -r wn_med wn_min wn_max wn_n <<< "$w_new"
if [ "$wo_n" -lt "$COUNT" ] || [ "$wn_n" -lt "$COUNT" ]; then
	echo "GATE5 FAIL: Write A/B 样本数不足（n=$wo_n/$wn_n < $COUNT）" >&2
	exit 1
fi
w_reg=$(pct_delta "$wo_med" "$wn_med")
# 证据：Write 族全部子基准中位（G1 四子基准口径全记录，准出证据）
for sub in 100B-ProdGuards 100B-FixedClock 100B-SizeOnly 64KB-ProdGuards; do
	s=$(must_stats "$T/aa2-write.txt" "BenchmarkWrite/$sub" "ns/op")
	echo "  [证据] BenchmarkWrite/$sub ns/op 中位/min/max/n: $s"
done
echo "  [A/B] Write 热路径: Old(100B-FixedClock) 中位=${wo_med}ns [${wo_min},${wo_max}] | New(WriteWithStats) 中位=${wn_med}ns [${wn_min},${wn_max}] | 回归=${w_reg}%（上限 ≤${WRITE_REG_MAX}%，01 G1）"
if ! fcmp "$w_reg" "<=" "$WRITE_REG_MAX"; then
	echo "GATE5 FAIL: Write ns/op 中位回归 ${w_reg}% > ${WRITE_REG_MAX}%（01 G1；C4 开启态 Write 热路径增量超预算）" >&2
	exit 1
fi

# ---- A/B ②：Healthy rotate Δns ≤5ns（01 G2；runABAlternating 交错配对载体）----
r_old=$(must_stats "$T/aa2-rotate.txt" "BenchmarkRotateAB/Bare" "old-ns/op")
r_new=$(must_stats "$T/aa2-rotate.txt" "BenchmarkRotateAB/Bare" "new-ns/op")
read -r ro_med ro_min ro_max ro_n <<< "$r_old"
read -r rn_med rn_min rn_max rn_n <<< "$r_new"
if [ "$ro_n" -lt "$COUNT" ] || [ "$rn_n" -lt "$COUNT" ]; then
	echo "GATE5 FAIL: RotateAB/Bare 样本数不足（n=$ro_n/$rn_n < $COUNT）" >&2
	exit 1
fi
r_dns=$(awk -v o="$ro_med" -v n="$rn_med" 'BEGIN { printf "%.2f", n - o }')
echo "  [A/B] Healthy rotate (RotateAB/Bare, 101 配对样本×${COUNT} 次): old 中位=${ro_med}ns [${ro_min},${ro_max}] | new 中位=${rn_med}ns [${rn_min},${rn_max}] | Δ=${r_dns}ns（上限 ≤${ROTATE_DNS_MAX}ns，01 G2）"
if ! fcmp "$r_dns" "<=" "$ROTATE_DNS_MAX"; then
	echo "GATE5 FAIL: Healthy rotate Δns ${r_dns} > ${ROTATE_DNS_MAX}ns（01 G2：一次 atomic.Bool.Load + 分支预算超标）" >&2
	exit 1
fi
# Full-N10（C1 尖峰对照）仅记录证据，不断言阈值（05 §5.3 断言面不含该项）
f_old=$(must_stats "$T/aa2-rotate.txt" "BenchmarkRotateAB/Full-N10" "old-ns/op")
f_new=$(must_stats "$T/aa2-rotate.txt" "BenchmarkRotateAB/Full-N10" "new-ns/op")
echo "  [证据] RotateAB/Full-N10 old/new（中位 min max n）: $f_old | $f_new"

# ---- ③：StatsSnapshot/Enabled ≤25 allocs/事件 + LockedSection ≤1µs（01 G4）----
go_bench "$T/t2-stats.txt" -bench 'BenchmarkStatsSnapshot/(Enabled|LockedSection)' -benchmem -run '^$' -count="$COUNT"
s_allocs=$(must_stats "$T/t2-stats.txt" "BenchmarkStatsSnapshot/Enabled" "allocs/op")
read -r sa_med sa_min sa_max sa_n <<< "$s_allocs"
if [ "$sa_n" -lt "$COUNT" ]; then
	echo "GATE5 FAIL: StatsSnapshot/Enabled 样本数不足（n=$sa_n < $COUNT）" >&2
	exit 1
fi
echo "  [层2] StatsSnapshot/Enabled allocs/事件 中位=${sa_med} [${sa_min},${sa_max}]（上限 ≤${STATS_ALLOCS_MAX}，01 G4 v1 json.Marshal 口径复核）"
if ! fcmp "$sa_med" "<=" "$STATS_ALLOCS_MAX"; then
	echo "GATE5 FAIL: StatsSnapshot/Enabled allocs/事件中位 ${sa_med} > ${STATS_ALLOCS_MAX}（01 G4）" >&2
	exit 1
fi
l_ns=$(must_stats "$T/t2-stats.txt" "BenchmarkStatsSnapshot/LockedSection" "ns/op")
read -r ln_med ln_min ln_max ln_n <<< "$l_ns"
if [ "$ln_n" -lt "$COUNT" ]; then
	echo "GATE5 FAIL: LockedSection 样本数不足（n=$ln_n < $COUNT）" >&2
	exit 1
fi
echo "  [层2] LockedSection 锁内段 中位=${ln_med}ns [${ln_min},${ln_max}]（上限 ≤${LOCKED_NS_MAX}ns = 1µs，01 G4 同机口径；P9：禁止跨平台外推）"
if ! fcmp "$ln_med" "<=" "$LOCKED_NS_MAX"; then
	echo "GATE5 FAIL: LockedSection 锁内段中位 ${ln_med}ns > ${LOCKED_NS_MAX}ns（01 G4 ≤1µs）" >&2
	exit 1
fi

echo "GATE5 PASS: 层1 allocs=B=0 全过（Write×4/WriteWithStats/StatsSnapshot-Disabled）+白盒 PASS；层2 A/A 噪声地板=${aa_floor}%(<${NOISE_MAX}) | Write Old/New 中位=${wo_med}/${wn_med}ns 回归=${w_reg}%(≤${WRITE_REG_MAX}) | RotateAB/Bare Old/New=${ro_med}/${rn_med}ns Δ=${r_dns}ns(≤${ROTATE_DNS_MAX}) | StatsEnabled allocs=${sa_med}(≤${STATS_ALLOCS_MAX}) | LockedSection=${ln_med}ns(≤${LOCKED_NS_MAX})"
