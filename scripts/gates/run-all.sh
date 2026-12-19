#!/usr/bin/env bash
# run-all.sh — 顺序执行全部门禁（gate-1~5；下方 gate-*.sh 通配自动发现，
# 字典序 gate-5-performance.sh 排末位，05 §5.3 认可），汇总 PASS/FAIL。
# gate-1 四轮各写入 1GB（轮过即删轮目录，峰值磁盘 ~1.3GB、总耗时 4×分钟级）；
# gate-5 双层基准轮（A/A 双跑 + A/B -count=5）同为分钟级，均属预期耗时。
# 用法: scripts/gates/run-all.sh

set -uo pipefail
export LC_ALL=C

DIR="$(cd "$(dirname "$0")" && pwd)"

(cd "$DIR/../.." && go build -o bin/rotatelogs .) || { echo "BUILD FAILED" >&2; exit 1; }

failed=0
total=0
for g in "$DIR"/gate-*.sh; do
	total=$((total + 1))
	echo "=== $(basename "$g") ==="
	if bash "$g"; then
		:
	else
		failed=$((failed + 1))
		echo "--- ^^ FAILED: $(basename "$g")" >&2
	fi
	echo
done

echo "================================"
if [ "$failed" -eq 0 ]; then
	echo "GATES ALL PASS ($total/$total)"
	exit 0
fi
echo "GATES FAILED: $failed/$total 项失败" >&2
exit 1
