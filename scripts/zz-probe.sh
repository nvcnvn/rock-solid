#!/bin/bash
# zz-probe.sh <cfg> [SPEC]: WIP, counts a configuration's distinct states by class.
set -euo pipefail
cd "$(dirname "$0")/.."
scripts/models.sh fetch
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
cp models/epoch/*.tla "$t"
awk -v spec="${2:-}" -v plans="${3:-}" '/^SPECIFICATION/ && spec != "" {print "SPECIFICATION " spec; next}
	/^ *Plans <-/ && plans != "" {print "    Plans <- " plans; next}
	{print} /^INVARIANTS/ {print "    Probe"}' "models/epoch/$1.cfg" >"$t/p.cfg"
grep -q Probe "$t/p.cfg"
cd "$t"
s=$SECONDS
set +e
java -Xmx"${HEAP:-4g}" -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers "${WORKERS:-4}" -metadir "$t/meta" -config p.cfg zz_probe.tla 2>&1 |
	awk '/^"?@/ {gsub(/"/, ""); n[$0]++; next} {print > "/dev/stderr"} END {for (k in n) print "CLASS", n[k], k}' 2>"$t/err" | sort -k2,2nr >"$t/cls"
set -e
grep -aE "PLANS|Error|rror:|violated|distinct states found|depth of|Finished" "$t/err" | tail -40
echo "PROBE $1 ${2:-} ${3:-} $((SECONDS - s))s classes $(wc -l <"$t/cls") states $(awk '{s+=$2} END {print s+0}' "$t/cls")"
gzip -9 <"$t/cls" | base64 | tr -d '\n' | fold -w 4000 | sed 's/^/Z /'
echo
