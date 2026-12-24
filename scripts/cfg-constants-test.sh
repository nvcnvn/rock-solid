#!/bin/bash
# Tests scripts/cfg-constants.sh on models of its own.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/m"
cat >"$tmp/m/m.tla" <<'X'
---- MODULE m ----
\* CONSTANT Commented
(* CONSTANTS Blocked,
   Out *)
EXTENDS Naturals,
        FiniteSets
CONSTANTS
    Nodes, Max,  \* two on a line, a comma, in the comment
    Rule         \* the last
CONSTANT Alone
CONSTANT Op(_, _), After
VARIABLE x
Init == x = 0
====
X
printf -- '---- MODULE wide ----\nEXTENDS m, Sequences\nCONSTANTS\n    Wide \\* its own\nWInit == Init\n====\n' >"$tmp/m/wide.tla"
printf 'SPECIFICATION Spec\nCONSTANTS\n    Nodes = {a, b}\n    Max = 1\n    Rule = TRUE\n    Alone <- One\n    Op <- Two  After=3\nINVARIANTS\n    TypeOK\n' >"$tmp/m/ci.cfg"
{ printf '\\* expect: X\n\\* module: wide\n'; sed 's/^CONSTANTS/&\n    Wide = TRUE/' "$tmp/m/ci.cfg"; } >"$tmp/m/ci-wide.cfg"

# says WANT...: it fails and prints each WANT; says alone: it passes.
says() {
	local out rc=0 w
	out=$(scripts/cfg-constants.sh "$tmp" 2>&1) || rc=$?
	[ $rc = $(($# > 0)) ] || { echo "cfg-constants-test: line ${BASH_LINENO[0]}: exit $rc: $out" >&2; exit 1; }
	for w; do grep -qxF "$w" <<<"$out" || { echo "cfg-constants-test: line ${BASH_LINENO[0]}: no '$w' in: $out" >&2; exit 1; }; done
	[ "$(grep -c . <<<"$out")" = $# ] || [ -z "$out" ] || { echo "cfg-constants-test: line ${BASH_LINENO[0]}: more than asked: $out" >&2; exit 1; }
}
says
sed -i.bak 's/^    Rule = TRUE$/    \\* Rule = TRUE/' "$tmp/m/ci-wide.cfg"
says 'cfg-constants: models/m/ci-wide.cfg leaves unset: Rule (m.tla)'
sed -i.bak '/Alone/d' "$tmp/m/ci.cfg"
sed -i.bak '/Wide = /d' "$tmp/m/ci-wide.cfg"
says 'cfg-constants: models/m/ci.cfg leaves unset: Alone (m.tla)' 'cfg-constants: models/m/ci-wide.cfg leaves unset: Wide (wide.tla) Rule (m.tla)'
sed -i.bak 's/^\\\* module: wide$/\\* module: gone/' "$tmp/m/ci-wide.cfg"
says 'cfg-constants: models/m/ci.cfg leaves unset: Alone (m.tla)' 'cfg-constants: models/m/ci-wide.cfg: no module gone'
rm "$tmp"/m/*.cfg
says "cfg-constants: no specs or no configurations under $tmp"
echo "cfg-constants-test: ok"
