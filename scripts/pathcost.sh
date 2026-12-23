#!/bin/bash
# Happy-path cost: for each models/<model>/pathcost-*.cfg, the shortest behavior that reaches the
# goal its header names, found by TLC's breadth-first search with one worker as the counterexample
# to "the goal never happens", its steps and how many of them write durable state.
#   scripts/pathcost.sh <model> [pathcost-*.cfg ...]
#   scripts/pathcost.sh --check [--update] <model> ...   compares them with scripts/path-cost.tsv, where a path may take no
#                                                        more, by the rules of scripts/fault-cost.sh; lint runs it for the
#                                                        models a change touches
# A pathcost configuration opens with
#   \* goal: <state predicate of the model's spec>
#   \* def: <Name> == <expression>     any number, e.g. a plan set the configuration substitutes
#   \* durable: <variable> ...         what a disk or a commit keeps. A step that changes any of them counts once,
#                                      however many writes it stands for, and a Crash step never, as it only loses state
# and checks the invariant NotYet, which this script defines as ~(goal) in a module extending the spec.
set -euo pipefail
cd "$(dirname "$0")/.."
usage="usage: $0 <model> [pathcost-*.cfg ...] | --check [--update] <model> ..."
if [ "${1:-}" = --check ]; then
	shift
	update=
	[ "${1:-}" != --update ] || { update=--update; shift; }
	[ $# -ge 1 ] || { echo "$usage" >&2; exit 2; }
	t=$(mktemp -d)
	trap 'rm -rf "$t"' EXIT
	: >"$t/rows"
	for m; do
		TABLE=$t/rows scripts/pathcost.sh "$m"
	done
	# The paths of the models not asked for stand as they are.
	awk -F'[/\t]' 'NR == FNR { if (FNR > 1) asked[$1] = 1; next } /^#/ || $1 == "path" || $1 in asked { next } { print }' \
		<(printf 'path\n'; printf '%s\n' "$@") scripts/path-cost.tsv >>"$t/rows"
	{ printf 'path\tsteps\tdurable_steps\n'; LC_ALL=C sort "$t/rows"; } >"$t/table"
	scripts/fault-cost.sh --compare scripts/path-cost.tsv "$t/table" $update
	exit
fi
[ $# -ge 1 ] || { echo "$usage" >&2; exit 2; }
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
	durable=$(sed -n 's/^\\\* durable: *//p' "models/$model/$cfg")
	[ -n "$goal" ] || { echo "$cfg: no \"\\* goal:\" line" >&2; exit 1; }
	{
		printf -- '---- MODULE pathcost ----\nEXTENDS %s\nNotYet == ~(%s)\n' "$model" "$goal"
		sed -n 's/^\\\* def: *//p' "models/$model/$cfg"
		echo ====
	} >"$tmp/pathcost.tla"
	cp "models/$model/$cfg" "$tmp/pathcost.cfg"
	(cd "$tmp" && java -Xmx"${HEAP:-4g}" -Djava.io.tmpdir="$tmp" -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers 1 \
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
	# A state lists every variable as "/\ name = value", a long value over several lines.
	n=$(awk -v names="$durable" 'BEGIN { split(names, d, " "); for (i in d) keep[d[i]] = 1 }
		/^State [0-9]+: / { crash[++state] = /<Crash/; v = ""; next }
		/^$/ { v = ""; next }
		state && /^\/\\ [A-Za-z0-9_]+ = / { v = $2 }
		state && v in keep { is[state, v] = is[state, v] $0 }
		END { for (v in keep) if (!((1, v) in is)) { print "pathcost: no variable " v " in the trace" >"/dev/stderr"; exit 1 }
			for (s = 2; s <= state; s++) { w = 0; for (v in keep) if (is[s, v] != is[s - 1, v]) w = !crash[s]; n += w }; print n + 0 }' "$tmp/out")
	echo "  durable steps $n"
	[ -z "${TABLE:-}" ] || printf '%s/%s\t%d\t%d\n' "$model" "${cfg%.cfg}" "$(wc -l <<<"$steps")" "$n" >>"$TABLE"
done
