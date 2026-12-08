#!/bin/bash
# Happy-path cost: for each models/<model>/pathcost-*.cfg, the shortest behavior that reaches the
# goal its header names, found by TLC's breadth-first search with one worker as the counterexample
# to "the goal never happens", and its steps counted by kind.
#   scripts/pathcost.sh <model> [pathcost-*.cfg ...]
# A pathcost configuration opens with
#   \* goal: <state predicate of the model's spec>
#   \* def: <Name> == <expression>     any number, e.g. a plan set the configuration substitutes
#   \* kinds: <Action>[:line]=<kind> ... kinds of step, e.g. send, commit, sync; others count as other
# and checks the invariant NotYet, which this script defines as ~(goal) in a module extending the spec.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 1 ] || { echo "usage: $0 <model> [pathcost-*.cfg ...]" >&2; exit 2; }
scripts/models.sh fetch
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-$(sed -n 's/^version=//p' scripts/models.sh).jar
model=${1#models/}
shift
cfgs=${*:-$(cd "models/$model" && ls pathcost-*.cfg)}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp "models/$model"/*.tla "$tmp/"
for cfg in $cfgs; do
	goal=$(sed -n 's/^\\\* goal: *//p' "models/$model/$cfg")
	kinds=$(sed -n 's/^\\\* kinds: *//p' "models/$model/$cfg")
	[ -n "$goal" ] || { echo "$cfg: no \"\\* goal:\" line" >&2; exit 1; }
	{
		printf -- '---- MODULE pathcost ----\nEXTENDS %s\nNotYet == ~(%s)\n' "$model" "$goal"
		sed -n 's/^\\\* def: *//p' "models/$model/$cfg"
		echo ====
	} >"$tmp/pathcost.tla"
	cp "models/$model/$cfg" "$tmp/pathcost.cfg"
	(cd "$tmp" && java -Xmx"${HEAP:-4g}" -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 \
		-metadir "$tmp/meta" -config pathcost.cfg pathcost.tla) >"$tmp/out" 2>&1 || true
	rm -rf "$tmp/meta"
	if ! grep -q 'Invariant NotYet is violated' "$tmp/out"; then
		echo "$model/$cfg: goal not reached"
		tail -20 "$tmp/out"
		exit 1
	fi
	# Each state after the first is headed "State n: <Action line l, ...>"; a step is Action:l, as an
	# action TLC names by the disjunct of Next holding it is told apart by its line.
	steps=$(sed -n 's/^State [0-9]*: <\([A-Za-z0-9_]*\) line \([0-9]*\),.*/\1:\2/p' "$tmp/out")
	echo "$model/$cfg: $(wc -l <<<"$steps" | tr -d ' ') steps: $(tr '\n' ' ' <<<"$steps")"
	awk -v kinds="$kinds" 'BEGIN { n = split(kinds, kv, " "); for (i = 1; i <= n; i++) { split(kv[i], p, "="); k[p[1]] = p[2] } }
		{ split($1, a, ":"); c[($1 in k) ? k[$1] : (a[1] in k) ? k[a[1]] : "other"]++ }
		END { for (x in c) printf "  %s %d\n", x, c[x] }' <<<"$steps" | sort
done
