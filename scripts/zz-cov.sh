#!/bin/bash
# zz-cov.sh <cfg>: WIP, TLC's cost per expression of a configuration.
set -euo pipefail
cd "$(dirname "$0")/.."
scripts/models.sh fetch
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
cp models/epoch/*.tla "$t"; cp "models/epoch/$1.cfg" "$t/p.cfg"
m=$(sed -n 's/^\\\* module: *//p' "$t/p.cfg" | head -1)
cd "$t"
java -Xmx4g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 4 -coverage 60 -metadir "$t/meta" -config p.cfg "${m:-epoch}.tla" >"$t/out" 2>&1 || true
grep -E "distinct states found|Finished in|Error" "$t/out" | tail -5
awk '/The coverage statistics at/ {b=""} {b=b $0 "\n"} END {printf "%s", b}' "$t/out" >"$t/last"
echo "PROBE cov $1 lines $(wc -l <"$t/last")"
gzip -9 <"$t/last" | base64 | tr -d '\n' | fold -w 4000 | sed 's/^/Z /'
echo
