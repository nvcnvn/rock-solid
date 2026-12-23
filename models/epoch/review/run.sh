#!/bin/bash
# run.sh CFG [TLC flags]: one configuration of this folder, or of models/epoch, with 2 workers, on this commit's epoch.tla; with
# FROM=<commit>, on that commit's modules. A ctl_ or -bug configuration must fail, a tk- one with -simulate -depth 60, any other passes.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd); cfg=$1; shift
t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
if [ -n "${FROM:-}" ]; then git -C "$here/../../.." archive "$FROM:models/epoch" | tar x -C "$t"; else cp "$here"/../*.tla "$here"/../*.cfg "$t"; cp "$here"/*.tla "$here"/*.cfg "$t"; fi
m=$(sed -n 's/^\\\* module: *//p' "$t/$cfg" | head -1); mkdir "$t/java"; cd "$t"
[ "$cfg" = prim.cfg ] && m=prim
java -Xmx5g -Djava.io.tmpdir="$t/java" -XX:+UseParallelGC -cp "${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar" tlc2.TLC -workers 2 -metadir "$t/meta" -config "$cfg" "$@" "${m:-epoch}.tla"
