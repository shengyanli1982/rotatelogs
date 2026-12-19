#!/usr/bin/env bash
# gate-2 零数据丢失（§14.2-2，D7 时序）：
# 已知序列经 FIFO 持续写入 → 中途 kill -TERM → 关闭脚本持有的写端 fd3 解除
# 阻塞（ST-04 移交要点 1；若写端进程仍在写，其数据本身也会唤醒 Read，双保险）
# → exit 0 → 文件内容 == 输入前缀且末行完整（wc -l + head + cmp 三重校验：
# 若末行被截断，wc -l 不计该行而 cmp 会因多出残字节失败）。
#
# 与 runbook Step 6.3 的两处刻意偏差（实测驱动）：
# 1) 序列生成器 seq → awk：BSD seq（macOS）对大数值退化为 %g 科学计数法，
#    `seq 1 2000000` 末尾约 5 万行全为重复的 "2e+06"（实测 wc -l 甚至为
#    2000001），"已知序列"失去唯一性；awk printf "%d\n" 精确无重复。
# 2) 数据量 2M → 8M 行（约 63MB）：实测 2M 行 <1s 即写完，kill -TERM 落在
#    空闲期而非"中途"；8M 行确保 TERM 时写入仍在进行（不缩水，只加强）。
# 配置说明：固定名 pattern 显式 -t 0（隐式默认降级为警告、显式 -t >0 触发 M2
# 硬报错，2026-11-16 意图降级变更）；-s 100 保证 63MB 输入不触发大小
# 切分（单文件对账）；不能用 runbook 原文 "-s 0 -t 0"（M1 校验拒绝）。
#
# M4 扩展（05 §5.2，draft-2 Q3/S18 定稿，Leader 批准 2026-12-19）——基线轮
# 零改动保留，新增全开态两轮：
# 轮2 全开态单文件对账：基线口径加 --compress --compress-delay --stats-file；
#   -s 100 保证无切分 → 压缩/延迟事件不触发；stats 文件首事件前不存在属
#   契约，存在性不作断言；四重校验对 d.log 逐字复用。
# 轮3 全开态 -s 10 切分变体：同旗标高频切分，使压缩/延迟/切分事件路径在
#   零丢失四重校验下被执行。轮末 kill -TERM 后等待进程退出（在途压缩经
#   Close 的 compressWg.Wait 完成，禁止退出前抢读），随后重建流：
#   全部 .gz 按 mtime 升序（= FIFO 补压完成序 = 内容时间序）gzip -dc 解压
#   拼接 → 再按 mtime 升序拼接非 .gz 归档与活跃文件（= 最后写入时间序，
#   活跃文件恒为末位）；对重建流执行与基线轮逐字相同的四重校验。
#   排序口径与 05 §5.2 原文的一处刻意偏差（实测驱动，偏差注记同款先例）：
#   "归档名词典序即时间序"在固定名+压缩删源场景不成立——uniqueName 会重用
#   被压缩腾出的序号名（如首归档 d.log 压缩删源后，该名被新活跃文件重用；
#   且 "d.log.gz" 词典序恒排在 "d.log.N.gz" 之后），故按同句括号条款以
#   ModTime 全序为准（DA-2 口径）。mtime 取亚秒精度：Linux GNU
#   `stat -c %.Y`（纳秒）/ macOS BSD `stat -f %Fm`（浮点秒），两平台 man
#   页已核实（GNU coreutils stat 精度修饰符；BSD stat F 浮点 fmt 适用于
#   timespec 字段 a/m/c）。

set -euo pipefail
export LC_ALL=C

GATE_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$GATE_DIR/../.." && pwd)"
BIN="${ROTATELOGS_BIN:-$REPO_ROOT/bin/rotatelogs}"
# 默认 bin 每次强制重建，防止陈旧二进制静默测试旧代码；显式 ROTATELOGS_BIN 覆盖时按原样使用
[ -n "${ROTATELOGS_BIN:-}" ] || (cd "$REPO_ROOT" && go build -o bin/rotatelogs .)

LINES=8000000
gen() { awk -v n="$LINES" 'BEGIN { for (i = 1; i <= n; i++) printf "%d\n", i }'; }

T="$(mktemp -d)"
PID=""
WRITER=""
cleanup() {
	trap - EXIT
	exec 3>&- 2>/dev/null || true
	if [ -n "$PID" ]; then kill -KILL "$PID" 2>/dev/null || true; fi
	if [ -n "$WRITER" ]; then kill -KILL "$WRITER" 2>/dev/null || true; fi
	if [ -n "$T" ] && [ -d "$T" ]; then rm -rf "$T"; fi
}
trap cleanup EXIT

mkfifo "$T/fifo"
"$BIN" -s 100 -t 0 "$T/d.log" < "$T/fifo" > /dev/null 2> "$T/stderr" &
PID=$!
exec 3> "$T/fifo" # 脚本持有写端：生成器提前写完也不会触发 EOF
gen >&3 &
WRITER=$!

sleep 1 # 数据流动约 1 秒后中途终止
kill -TERM "$PID"
exec 3>&- # D7: 关闭最后的写端 → EOF 解除阻塞 Read

st=0
( sleep 15; kill -KILL "$PID" 2>/dev/null ) & wd=$! # 看门狗：防产品假死拖挂门禁
wait "$PID" || st=$?
kill "$wd" 2>/dev/null || true
wait "$wd" 2>/dev/null || true
PID=""
kill "$WRITER" 2>/dev/null || true # 生成器可能已因 SIGPIPE 退出
wait "$WRITER" 2>/dev/null || true
WRITER=""

if [ "$st" = "137" ]; then
	echo "GATE2 FAIL: kill -TERM + 关写端后进程 15s 未退出（假死，D7 时序未生效？）" >&2
	exit 1
fi
[ "$st" = "0" ] || { echo "GATE2 FAIL: exit=$st, want 0; stderr: $(cat "$T/stderr")" >&2; exit 1; }

[ -s "$T/d.log" ] || { echo "GATE2 FAIL: d.log 为空（数据全部丢失）" >&2; exit 1; }
N=$(wc -l < "$T/d.log" | tr -d ' ')
[ "$N" -gt 0 ] || { echo "GATE2 FAIL: d.log 无完整行（末行截断）" >&2; exit 1; }
if [ "$N" -ge "$LINES" ]; then
	echo "  注意: 生成器在 TERM 前已写完全部 $LINES 行（本机极快），仍验证零丢失"
fi

# 文件 == 输入前 N 行（无丢失、无重复、无截断）
cmp <(gen | head -n "$N") "$T/d.log" \
	|| { echo "GATE2 FAIL: 文件内容与输入前缀不一致" >&2; exit 1; }

# 末行完整性显式断言：最后一个字节必须是换行符
last=$(tail -c 1 "$T/d.log" | od -An -c | tr -d ' ')
[ "$last" = "\\n" ] || { echo "GATE2 FAIL: 末行截断（最后字节 [$last] != \\n）" >&2; exit 1; }

echo "  [轮1-基线] 中途 kill -TERM 后 exit 0；落盘 $N/$LINES 行 == 输入前缀，末行完整无截断"
n_base="$N"

# ===========================================================================
# M4 扩展：全开态两轮（05 §5.2；基线轮上方结构零改动，机制经下列函数复用）
# ===========================================================================

uname_s=$(uname -s)

# run_full_round 执行一轮全开态零丢失对账（机制与基线轮逐位一致：FIFO +
# 脚本持写端 fd3 + 中途 kill -TERM + 关 fd3 解除阻塞 + 15s 看门狗 + 退出码
# 断言）：$1=轮标签  $2=轮目录（独立 mktemp 子目录）  $3..=rotatelogs 旗标。
# 复用全局 PID/WRITER（cleanup trap 兜底杀残留进程的既有契约不动）。
run_full_round() {
	local label="$1" dir="$2" st wd
	shift 2

	echo "gate-2[$label]: 8M 行 FIFO 写入（$*），1s 后中途 kill -TERM …"
	mkfifo "$dir/fifo"
	"$BIN" "$@" "$dir/d.log" < "$dir/fifo" > /dev/null 2> "$dir/stderr" &
	PID=$!
	exec 3> "$dir/fifo" # 脚本持有写端：生成器提前写完也不会触发 EOF
	gen >&3 &
	WRITER=$!

	sleep 1 # 数据流动约 1 秒后中途终止（基线轮同口径）
	kill -TERM "$PID"
	exec 3>&- # D7: 关闭最后的写端 → EOF 解除阻塞 Read

	st=0
	( sleep 15; kill -KILL "$PID" 2>/dev/null ) & wd=$! # 看门狗：防产品假死拖挂门禁
	wait "$PID" || st=$?
	kill "$wd" 2>/dev/null || true
	wait "$wd" 2>/dev/null || true
	PID=""
	kill "$WRITER" 2>/dev/null || true # 生成器可能已因 SIGPIPE 退出
	wait "$WRITER" 2>/dev/null || true
	WRITER=""

	if [ "$st" = "137" ]; then
		echo "GATE2 FAIL[$label]: kill -TERM + 关写端后进程 15s 未退出（假死，D7 时序未生效？）" >&2
		exit 1
	fi
	[ "$st" = "0" ] || { echo "GATE2 FAIL[$label]: exit=$st, want 0; stderr: $(cat "$dir/stderr")" >&2; exit 1; }
}

# VERIFY_N 是 verify_zero_loss 的落盘行数出口（全局变量而非 stdout——stdout
# 保留给"注意"证据行，避免命令替换误捕获）。
VERIFY_N=""

# verify_zero_loss 对给定文件执行与基线轮逐字相同的四重校验（非空 + wc -l
# 行数 + cmp 输入前缀 + 末字节换行）：$1=轮标签  $2=对账文件。
verify_zero_loss() {
	local label="$1" file="$2" n lastbyte

	[ -s "$file" ] || { echo "GATE2 FAIL[$label]: $file 为空（数据全部丢失）" >&2; exit 1; }
	n=$(wc -l < "$file" | tr -d ' ')
	[ "$n" -gt 0 ] || { echo "GATE2 FAIL[$label]: $file 无完整行（末行截断）" >&2; exit 1; }
	if [ "$n" -ge "$LINES" ]; then
		echo "  注意[$label]: 生成器在 TERM 前已写完全部 $LINES 行（本机极快），仍验证零丢失"
	fi

	# 文件 == 输入前 n 行（无丢失、无重复、无截断）
	cmp <(gen | head -n "$n") "$file" \
		|| { echo "GATE2 FAIL[$label]: 文件内容与输入前缀不一致" >&2; exit 1; }

	# 末行完整性显式断言：最后一个字节必须是换行符
	lastbyte=$(tail -c 1 "$file" | od -An -c | tr -d ' ')
	[ "$lastbyte" = "\\n" ] || { echo "GATE2 FAIL[$label]: 末行截断（最后字节 [$lastbyte] != \\n）" >&2; exit 1; }

	VERIFY_N="$n"
}

# archives_by_mtime 输出轮目录内匹配文件路径，按 mtime 升序（每行一个）：
#	$1=轮目录  $2=gz（仅 *.gz）| plain（仅非 *.gz）
# 匹配面 = 产品 D4 固定名变体集 {d.log, d.log.gz, d.log.[0-9]*}（fifo/stderr/
# rebuilt.stream/stats.json 均不匹配该模式集）。mtime 亚秒精度双分支见头注
# 偏差注记；输出 "epoch.小数 路径" 经 sort -n 数值序，cut -f2- 保留首个空格
# 之后的完整路径（mktemp 目录名不含空格/换行，防御性兼容带空格路径）。
archives_by_mtime() {
	local dir="$1" kind="$2" f
	for f in "$dir"/d.log "$dir"/d.log.gz "$dir"/d.log.[0-9]*; do
		[ -e "$f" ] || continue # glob 未命中时按字面量跳过
		case "$f" in
		*.gz) [ "$kind" = "gz" ] || continue ;;
		*) [ "$kind" = "plain" ] || continue ;;
		esac
		if [ "$uname_s" = "Darwin" ]; then
			stat -f '%Fm %N' "$f"
		else
			stat -c '%.Y %n' "$f"
		fi
	done | sort -n | cut -d' ' -f2-
}

# rebuild_stream 按 05 §5.2 轮3 细则拼接重建流（stdout；任一环失败返回非 0）：
# 全部 .gz 按 mtime 升序 gzip -dc 解压拼接（FIFO 补压最旧优先 + 在途至多 1 →
# 压缩完成序 = 内容时间序；.gz 集合恒为内容时间前缀），再接非 .gz 归档与
# 活跃文件按 mtime 升序（= 最后写入时间序，活跃文件收 TERM 前最后一笔写入
# 恒为末位）。病态场景（压缩三连败入放弃账本致旧档永久未压缩）会破坏前缀
# 不变量 → 四重校验 cmp 必失败，属应暴露的异常而非静默通过。
rebuild_stream() {
	local dir="$1" kind f list
	for kind in gz plain; do
		list=$(archives_by_mtime "$dir" "$kind") || return 1
		while IFS= read -r f; do
			[ -n "$f" ] || continue
			if [ "$kind" = "gz" ]; then
				gzip -dc "$f" || return 1
			else
				cat "$f" || return 1
			fi
		done <<< "$list"
	done
}

# ---- 轮2：全开态单文件对账（-s 100 无切分 → 压缩/延迟事件不触发；stats
# 首事件前不存在属契约，存在性不作断言，05 §5.2）----
d2="$(mktemp -d "$T/r2-full-s100.XXXXXX")"
run_full_round "轮2-全开态-单文件" "$d2" -s 100 -t 0 --compress --compress-delay --stats-file "$d2/stats.json"
verify_zero_loss "轮2-全开态-单文件" "$d2/d.log"
n2="$VERIFY_N"
echo "  [轮2-全开态-单文件] exit 0；落盘 $n2/$LINES 行 == 输入前缀，末行完整（四重校验过）"

# ---- 轮3：全开态 -s 10 切分变体（压缩/延迟/切分事件路径 + 重建流对账）----
d3="$(mktemp -d "$T/r3-full-s10.XXXXXX")"
run_full_round "轮3-全开态-s10切分" "$d3" -s 10 -t 0 --compress --compress-delay --stats-file "$d3/stats.json"
# run_full_round 已 wait 进程退出且断言 exit 0——在途压缩经 Close 的
# compressWg.Wait 收敛完毕，此刻读取归档无抢读风险（05 §5.2 禁止退出前抢读）
rebuilt="$d3/rebuilt.stream"
if ! rebuild_stream "$d3" > "$rebuilt"; then
	echo "GATE2 FAIL[轮3-全开态-s10切分]: 重建流失败（gzip -dc 解压或拼接出错）" >&2
	exit 1
fi
verify_zero_loss "轮3-全开态-s10切分" "$rebuilt"
n3="$VERIFY_N"
gz_n=$(archives_by_mtime "$d3" gz | wc -l | tr -d ' ')
pl_n=$(archives_by_mtime "$d3" plain | wc -l | tr -d ' ')
echo "  [轮3-全开态-s10切分] exit 0；对账面: .gz=${gz_n} 个、非 .gz（含活跃）=${pl_n} 个；重建流 $n3/$LINES 行 == 输入前缀，末行完整（四重校验过）"
if [ "$gz_n" -eq 0 ] && [ "$pl_n" -le 1 ]; then
	echo "  注意[轮3]: TERM 前未发生切分（本机 1s 内写入 <10MB），本轮退化为单文件对账（四重校验仍有效）"
fi

echo "GATE2 PASS: 三轮零丢失全过——基线 $n_base 行、全开态单文件 $n2 行、全开态 -s 10 重建流 $n3 行（输入共 $LINES 行）；各轮中途 kill -TERM 后 exit 0，四重校验末行完整无截断"
