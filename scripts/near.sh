#!/bin/bash
# Near-trace search ("Triage of a failing seed" in docs/design/protocol-models.md): the state the spec
# took a trace to, STEPS steps before the line that broke one of the model's invariants, becomes TLC's
# Init, and TLC explores the model's whole Next from it to DEPTH steps with the model's invariants that
# the trace spec checks, going on past each violation. Prints each counterexample found once, by its
# invariant and its actions, and leaves the search as near_<name>.tla and near-<name>.cfg in OUT. They
# are a search aid, not a regression check of the model's fix: NearInit is a state of the unfixed
# model, which the fix may leave unreachable (the search then still fails) or ill-typed.
#   scripts/near.sh [-steps 5] [-depth 15] [-issue n] [-out dir] file.trace
# -issue names the files near-<n> and puts them in models/<model>/ (OUT overrides), else they are named
# after the trace and go to the work directory. The trace's check comes from scripts/conform.sh, reused
# from KEEP when it holds it. TLC runs WORKERS (default 4) workers, HEAP (default 4g), NEAR_SECONDS
# (default 600); run it under the resource ledger.
set -euo pipefail
cd "$(dirname "$0")/.."
steps=5 depth=15 issue= out=
while [ $# -gt 1 ]; do
	case $1 in
	-steps) steps=$2 ;;
	-depth) depth=$2 ;;
	-issue) issue=$2 ;;
	-out) out=$2 ;;
	*) break ;;
	esac
	shift 2
done
trace=${1:?usage: $0 [-steps k] [-depth d] [-issue n] [-out dir] file.trace}
work=${KEEP:-$(mktemp -d)}
export KEEP=$work
base=$(basename "$trace" .trace)
case $base in voters-*) m=voters t=voters ;; lease-*) m=epoch t=lease ;; *) m=epoch t=epoch ;; esac
dir=$work/check/$base
scripts/conform.sh "$trace" >"$work/near-conform.out" || true
verdict=$(head -1 "$dir/verdict" 2>/dev/null || echo "no verdict")
inv=$(sed -n 's/^invariant \([A-Za-z0-9_]*\) broken by line \([0-9]*\).*/\1/p' <<<"$verdict")
if [ -z "$inv" ] || ! grep -q "^$inv ==" "models/$m/$m.tla"; then
	echo "near: $base: $verdict: no invariant of $m broke, nothing to search from"
	exit 2
fi
name=${issue:-${base//-/_}}
[ -n "$out" ] || { [ -n "$issue" ] && out=models/$m || out=$work; }
mkdir -p "$out"
[ "$out" -ef "models/$m" ] || cp "models/$m/$m.tla" "$out/"
mod=near_$name cfg=near-$name.cfg

# The behavior TLC printed for the check: state k's conjuncts of the model's variables, the trace spec's own dropped.
tvars=" $(sed -n 's/^VARIABLES* //p' "models/$m/trace_$t.tla" | tr ',' ' ') "
awk -v back="$steps" -v tvars="$tvars" '
	/^State [0-9]+:/ { n++; on = 1; next }
	on && NF == 0 { on = 0; next }
	on { s[n] = s[n] $0 "\n" }
	END {
		k = n - back > 1 ? n - back : 1
		printf "%d %d\n", k, n
		m = split(s[k], l, "\n")
		for (i = 1; i <= m; i++) {
			split(l[i], w, " ")
			if (w[1] == "/\\") keep = index(tvars, " " w[2] " ") == 0
			if (keep && l[i] != "") print "    " l[i]
		}
	}
' "$dir/out" >"$work/near-state"
read -r from total <"$work/near-state"
# The model's invariants the trace spec checks, directly or through an AtEnd wrapper; a state that breaks
# one is reported and not explored past, so each counterexample is a first violation.
invs=$(awk '/^INVARIANTS?/ { on = 1; next } /^[A-Z]/ { on = 0 } on && NF { print $1 }' "$dir/trace_$t.cfg" |
	while read -r i; do
		i=$(sed -nE "s#^$i == line <= Len\(Trace\) \\\\/ ([A-Za-z0-9_]+)\$#\1#p" "models/$m/trace_$t.tla" | grep . || echo "$i")
		if grep -q "^$i ==" "models/$m/$m.tla"; then echo "$i"; fi
	done)
{
	echo "---- MODULE $mod ----"
	echo "\\* scripts/near.sh: trace $base's state $from of $total, $steps steps before $inv broke."
	echo "EXTENDS $m, Integers, TLC"
	sed -n '3,/^Trace == <</p' "$dir/trace_data.tla" | sed '$d'
	awk '/^T[A-Z][A-Za-z0-9]*(\(.*\))? ==/ { on = 1 } /^[^ \t]/ && !/^T[A-Z][A-Za-z0-9]*(\(.*\))? ==/ { on = 0 } on' "models/$m/trace_$t.tla"
	echo "NearInit =="
	sed 1d "$work/near-state"
	echo "NearDepth =="
	echo "    /\\ TLCGet(\"level\") <= $depth"
	printf '    /\\ %s\n' $invs
	echo "===="
} >"$out/$mod.tla"
{
	echo "\\* module: $mod"
	echo "\\* scripts/near.sh $base, $steps steps back, depth $depth, from the unfixed model's state: a search aid, not the fix's regression check."
	echo "INIT NearInit"
	echo "NEXT Next"
	awk '/^CONSTANTS?/ { on = 1 } /^[A-Z]/ && !/^CONSTANTS?/ { on = 0 } on' "$dir/trace_$t.cfg"
	echo "CONSTRAINT NearDepth"
	echo "CHECK_DEADLOCK FALSE"
	echo "INVARIANTS"
	printf '    %s\n' $invs
} >"$out/$cfg"

jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar
start=$SECONDS
rc=0
(cd "$out" && perl -e 'alarm shift; exec @ARGV' "${NEAR_SECONDS:-600}" java -Xmx"${HEAP:-4g}" -XX:+UseParallelGC -cp "$jar" \
	tlc2.TLC -workers "${WORKERS:-4}" -continue -metadir "$work/near-meta" -config "$cfg" "$mod.tla") >"$work/near.out" 2>&1 || rc=$?
rm -rf "$work/near-meta"
secs=$((SECONDS - start))
how="searched to depth $depth in ${secs}s"
[ "$rc" != 142 ] || how="cut at ${secs}s before depth $depth"
grep -q '^Finished\|states generated' "$work/near.out" || [ "$rc" = 142 ] || {
	echo "near: TLC failed on $out/$mod.tla:"
	grep -m5 -E 'Error|error|Exception' "$work/near.out"
	exit 1
}
# Each violation: its invariant and the actions from the near Init, one row per distinct pair with its count.
awk '
	/^Error: Invariant [A-Za-z0-9_]* is violated/ { if (inv != "") row(); inv = $3; acts = ""; next }
	inv != "" && /^State [0-9]+: </ { a = $3; sub(/^</, "", a); sub(/\(.*/, "", a); if (a != "Initial") acts = acts (acts == "" ? "" : " > ") a; next }
	inv != "" && /^(Error: The behavior|$|\/\\|  )/ { next }
	inv != "" { row() }
	END { if (inv != "") row() }
	function row() { c[inv ": " (acts == "" ? "the start state already" : acts)]++; inv = "" }
	END { for (k in c) printf "%5d  %s\n", c[k], k }
' "$work/near.out" | sort -rn >"$work/near-found"
echo "near: from state $from of $total of $base ($steps steps before $inv broke), $how: $(wc -l <"$work/near-found" | tr -d ' ') distinct counterexamples; $out/$cfg"
cat "$work/near-found"
