#!/bin/bash
# PART=k/n SECS=30 MODES="sim bfs" probe/run.sh "<glob of model/cfg>"...: each configuration's probes, JOBS at once, one worker each.
set -u
cd "$(dirname "$0")"
../scripts/models.sh fetch || exit 1
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar
export jar SECS=${SECS:-30} tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
part=${PART:-1/1}
for g in "$@"; do ls $g; done | awk -v k=${part%/*} -v n=${part#*/} 'NR % n == k % n' >"$tmp/list"
for m in ${MODES:-sim bfs}; do sed "s/^/$m /" "$tmp/list"; done >"$tmp/runs"
one() {
	mode=$1 cfg=$2; m=${cfg%/*} c=${cfg#*/}; o=$tmp/$mode.$m.$c
	mod=$(sed -n 's/^\\\* module: *//p' "$cfg" | head -1); flags=
	[ $mode = bfs ] || flags="-simulate -depth 100"
	mkdir -p "$o.tmp"; t0=$SECONDS
	(cd $m && perl -e 'alarm shift; exec @ARGV' $SECS java -Djava.io.tmpdir="$o.tmp" -Xmx${XMX:-1000m} -XX:+UseSerialGC -cp $jar tlc2.TLC $flags -workers ${W:-1} -metadir "$o.meta" -config $c ${mod:-$m}.tla >"$o" 2>&1)
	rc=$?; rm -rf "$o.meta" "$o.tmp"
	echo "RUN $mode $cfg rc=$rc s=$((SECONDS - t0)) end=$(grep -c "^Model checking completed\|^Error: \(Invariant\|Action property\|Temporal\)\|^Finished in" "$o") $(grep -o '"DECIDES", [0-9]*' "$o" | grep -o '[0-9]*$' | sort -nu | tr '\n' ',') $(grep -m2 '^Error:' "$o" | tr '\n' ' ' | cut -c1-160)"
	! grep -q 'threw an unexpected\|^Error: Evaluating' "$o" || echo "ERR $mode $cfg $(grep -o 'failed to evaluate.*\|Attempted[^.]*\|[Ll]ine [0-9]*, col[a-z]* [0-9]* to' "$o" | tail -40 | tr '\n' ';')"
}
export -f one
xargs -P "${JOBS:-4}" -L1 bash -c 'one $0 $1' <"$tmp/runs"
