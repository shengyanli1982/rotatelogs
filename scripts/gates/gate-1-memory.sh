#!/usr/bin/env bash
# gate-1 内存稳定（§14.2-1；M4 扩展为四轮，05 §5.1，draft-2 Q4/S18 定稿）：
# 轮1 基线（既有断言零改动）：yes | head -c 1GB 持续写入 + -s 10 -t 0 高频切分
#   （约 103 次），断言 max RSS ≤ 16MB 且切分文件数 ≥ 100（2026-11-13 用户
#   裁定修订，原 <10MB 与 Go runtime 基线 ~8MB 物理冲突）。
# 轮2 全开态：基线口径 + --compress --compress-delay --stats-file（C3+C1+C4
#   全开）；断言面同基线（exit 0 + RSS + ≥100 文件），另断言 ≥1 个 .gz 证明
#   压缩路径确实被执行（防旗标静默失效退化为基线轮）。
# 轮3 全开态+清理变体（Q4 定稿，Leader 批准 2026-12-19）：轮2 基础加 -b 5——
#   清理+补压交互的最大内存场景（清理扫描/排序尾部+账本+stats 快照同时在场
#   的峰值 RSS）；文件数受 -b 5 有界，不做 ≥100 断言，断言 exit 0 + RSS +
#   ≥1 个 .gz。
# 轮4 仅压缩积压（最大风险场景，审计 B 节）：--compress 无清理无延迟——高频
#   切分制造 skip 积压 + pendingHint 扫描 + .gz 无限累积；断言面同轮2。
# 四轮统一口径：1GB 数据量 / -s 10 -t 0 / 阈值 16MB，禁止缩水数据量
#   （runbook focus_prompt 既有纪律）。耗时 4×分钟级属预期。
# macOS /usr/bin/time -l（bytes）/ Linux /usr/bin/time -v（kbytes）测 max RSS，
#   双分支提取保持（提为脚本内函数复用，05 §5.1 建议）。
# 每轮独立 mktemp 子目录，轮内断言全过后即删除轮目录——峰值磁盘维持单轮量级
#   （~1.3GB），失败路径由 EXIT trap 兜底清理。

set -euo pipefail
export LC_ALL=C

GATE_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$GATE_DIR/../.." && pwd)"
BIN="${ROTATELOGS_BIN:-$REPO_ROOT/bin/rotatelogs}"
# 默认 bin 每次强制重建，防止陈旧二进制静默测试旧代码；显式 ROTATELOGS_BIN 覆盖时按原样使用
[ -n "${ROTATELOGS_BIN:-}" ] || (cd "$REPO_ROOT" && go build -o bin/rotatelogs .)

T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT

uname_s=$(uname -s)
# max RSS 上限（既有基线轮断言值，四轮共用，禁止放宽）：
# darwin "maximum resident set size" 单位 bytes；linux "Maximum resident set size" 单位 kbytes
if [ "$uname_s" = "Darwin" ]; then
	rss_limit=16777216
	rss_unit="bytes"
else
	rss_limit=16384
	rss_unit="kbytes"
fi

# RESULTS 累积逐轮结果（label: RSS/文件数），供最终 GATE1 PASS 行汇总输出
# （05 §5.1："GATE1 PASS 输出逐轮 RSS 与文件数"）。
RESULTS=""

# run_memory_round 执行一轮 1GB 内存门禁并完成该轮全部断言：
#	$1=轮标签（ASCII，用于 time 输出文件名与证据行）
#	$2=轮目录（独立 mktemp 子目录）
#	$3=最少切分文件数（0=该项不断言——轮3 文件数受 -b 5 有界）
#	$4=最少 .gz 文件数（0=该项不断言）
#	$5..=附加 rotatelogs 旗标（基线轮为空，命令行与既有基线逐字节一致）
# 统一断言面：rotatelogs 退出码 0、RSS 解析成功、RSS < rss_limit（= 16MB，
# 既有比较语义 -lt 保持不变）。RSS 提取与断言即 05 §5.1 "提为脚本内函数"。
run_memory_round() {
	local label="$1" dir="$2" min_files="$3" min_gz="$4"
	shift 4
	local extra="" st rss files gzs
	[ $# -eq 0 ] || extra=" $*"

	echo "gate-1[$label]: 1GB 写入 + -s 10 -t 0${extra}，采样 max RSS …"

	# 管道中 yes 因 head 关闭管道收到 SIGPIPE 属预期，用 PIPESTATUS 只取 time 的退出码
	# （与既有基线轮处置逐位一致）
	set +o pipefail
	if [ "$uname_s" = "Darwin" ]; then
		yes | head -c 1073741824 | /usr/bin/time -l "$BIN" -s 10 -t 0 "$@" "$dir/m.log" 2> "$T/time-$label.out"
		st=${PIPESTATUS[2]}
	else
		yes | head -c 1073741824 | /usr/bin/time -v "$BIN" -s 10 -t 0 "$@" "$dir/m.log" 2> "$T/time-$label.out"
		st=${PIPESTATUS[2]}
	fi
	set -o pipefail

	[ "$st" = "0" ] || { echo "GATE1 FAIL[$label]: rotatelogs exit=$st" >&2; cat "$T/time-$label.out" >&2; exit 1; }

	# 提取 max RSS（darwin: "maximum resident set size" 单位 bytes；linux: kbytes）
	if [ "$uname_s" = "Darwin" ]; then
		rss=$(grep "maximum resident set size" "$T/time-$label.out" | awk '{print $1}')
	else
		rss=$(grep "Maximum resident set size" "$T/time-$label.out" | awk '{print $NF}')
	fi
	[ -n "$rss" ] || { echo "GATE1 FAIL[$label]: 未能从 time 输出解析 RSS" >&2; cat "$T/time-$label.out" >&2; exit 1; }

	# 切分产物计数（m.log* 含 .gz 与未压缩积压；stats.json/time 输出不匹配该模式）
	files=$(find "$dir" -maxdepth 1 -type f -name 'm.log*' | wc -l | tr -d ' ')
	gzs=$(find "$dir" -maxdepth 1 -type f -name 'm.log*.gz' | wc -l | tr -d ' ')

	# 证明确实发生了高频切分（1GB/10MB ≈ 103 个文件；基线轮既有断言，轮2/4 同口径）
	if [ "$min_files" -gt 0 ] && [ "$files" -lt "$min_files" ]; then
		echo "GATE1 FAIL[$label]: 切分文件数 $files < $min_files（-s 10 未生效？）" >&2
		exit 1
	fi
	# 证明压缩路径确实执行（轮2/3/4：≥1 个 .gz——防 --compress 旗标静默失效）
	if [ "$min_gz" -gt 0 ] && [ "$gzs" -lt "$min_gz" ]; then
		echo "GATE1 FAIL[$label]: .gz 文件数 $gzs < $min_gz（--compress 未生效？）" >&2
		exit 1
	fi

	echo "  [$label] max RSS = $rss $rss_unit（限制 < $rss_limit $rss_unit = 16MB）"
	echo "  [$label] 切分文件数 = $files（其中 .gz = $gzs）"
	if [ "$rss" -lt "$rss_limit" ]; then
		grep -E "maximum resident set size|Maximum resident set size" "$T/time-$label.out"
		RESULTS="${RESULTS}${RESULTS:+; }${label}: RSS=${rss}${rss_unit}/files=${files}"
	else
		echo "GATE1 FAIL[$label]: max RSS ${rss} ${rss_unit} > 16MB" >&2
		exit 1
	fi

	rm -rf "$dir" # 轮过即删：峰值磁盘维持单轮量级（失败路径由 trap 兜底）
}

# 轮1 基线（既有口径零改动：1GB / -s 10 -t 0 / ≥100 文件 / RSS≤16MB）
d="$(mktemp -d "$T/r1-baseline.XXXXXX")"
run_memory_round baseline "$d" 100 0

# 轮2 全开态（C3+C1+C4；无清理 → 归档累积，≥100 文件断言同基线）
d="$(mktemp -d "$T/r2-full.XXXXXX")"
run_memory_round full "$d" 100 1 --compress --compress-delay --stats-file "$d/stats.json"

# 轮3 全开态+清理变体（-b 5：清理+补压交互峰值；文件数有界不做下限断言）
d="$(mktemp -d "$T/r3-full-b5.XXXXXX")"
run_memory_round full-b5 "$d" 0 1 --compress --compress-delay --stats-file "$d/stats.json" -b 5

# 轮4 仅压缩积压（最大风险场景：skip 积压 + pendingHint 扫描 + .gz 无限累积）
d="$(mktemp -d "$T/r4-backlog.XXXXXX")"
run_memory_round backlog "$d" 100 1 --compress

echo "GATE1 PASS: 四轮 1GB 写入 max RSS 全部 ≤ 16MB，内存恒定（$RESULTS）"
