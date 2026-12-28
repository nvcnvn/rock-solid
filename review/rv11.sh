#!/bin/bash
# review/rv11.sh TEST FIRST COUNT PROCS [ENV=..]...: COUNT seeds of TEST in PROCS processes side by side.
set -uo pipefail
cd "$(dirname "$0")/.."
test=$1 first=$2 count=$3 procs=$4; shift 4
[ $# = 0 ] || export "$@"
pkg=${RV_PKG:-./internal/disklog}
bin=$(mktemp -d)
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod) go test -c -o "$bin/t" "$pkg" || exit 1
part=$((count / procs))
export GOMEMLIMIT=1GiB
cd "$pkg"
for ((i = 0; i < procs; i++)); do
	RV_FIRST=$((first + i * part)) RV_SEEDS=$part "$bin/t" -test.run "^$test\$" -test.v -test.timeout 55m > "$bin/$i.log" 2>&1 &
done
wait
for ((i = 0; i < procs; i++)); do
	echo "== part $i: $(tail -1 "$bin/$i.log")"
	grep -c RVSTAT "$bin/$i.log"
done
cat "$bin"/*.log | grep RVSTAT | sed 's/.*RVSTAT //' | awk -F' = ' '{n[$1]+=$2} END {for (k in n) print "TOTAL " k " = " n[k]}' | sort
echo "ERRLIST $(cat "$bin"/*.log | grep -o 'RVERR .*seed [0-9]*[^:]*\(: [A-Z]*\)\{0,1\}' | tr '\n' ';' | cut -c1-6000)"
awk '/RVERR/{p=0} /RVERR seed/{p=1} /RVSTAT/{p=0} /^panic|^fatal/{p=1} p' "$bin"/*.log | sed -E 's/replayed \[[0-9 ]{60,}\]/replayed [..]/; s/chunks \[[0-9 ]{60,}\]/chunks [..]/' | cut -c1-700 | head -${RV_LINES:-400}
