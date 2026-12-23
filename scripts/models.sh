#!/bin/bash
# Checks the TLA+ models under models/ with TLC 1.7.4. Each models/<name>/ holds the spec <name>.tla
# and its configurations: ci*.cfg, deep*.cfg and heavy*.cfg must pass, neg-*.cfg must fail, and a negative
# configuration's first line, "\* expect: <name>", names the invariant or property it must violate;
# TLC does not name a liveness property it finds violated, so a negative that expects one checks it
# alone.
#   scripts/models.sh [ci|deep|heavy|sim|fetch] [model | model/config.cfg ...]
#   scripts/models.sh deps model/config.cfg ...
# ci (the default) runs the ci and negative configurations, each failing past CI_LIMIT seconds
# (default 600, the budget on an M4 Pro; the gate workflow's runners, about 3 times slower, get
# 2000); deep runs the deep ones, each failing past DEEP_LIMIT (default 8100; the nightly runners
# get 19800); heavy runs the heavy ones, a deep configuration past those budgets, each failing past
# 12 hours, on the M4 Pro at milestones and never in CI; sim runs TLC's random simulation of each
# model's ci configurations at depth 100, splitting SIM_SECONDS (default 3600) per model evenly
# among them, each with a fresh seed, printed for replay. fetch only downloads TLC. sim skips
# fair configurations (a SPECIFICATION named Fair...): TLC 1.7.4's -simulate reports a liveness violation wherever a trace
# reaches a terminal state. A model/config.cfg argument, with or without a leading models/, runs that
# configuration alone; a near-*.cfg (scripts/near.sh) runs only so, and must pass. A configuration whose
# line "\* module: <name>" names a module of its own is checked against that module. TLC uses
# WORKERS (default 4) workers and a heap of HEAP (default 4g). deps prints the files a configuration's
# check reads: the module it checks, every module of its model's directory that module names, in turn,
# and the configuration, so a cache key over them changes only when the check can.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "${1:-}" = deps ]; then
	shift
	for arg in "$@"; do
		arg=${arg#models/}
		[[ $arg == */*.cfg ]] || { echo "usage: $0 deps model/config.cfg ..." >&2; exit 2; }
		dir=models/${arg%%/*}
		todo=$(sed -n 's/^\\\* module: *//p' "models/$arg" | head -1)
		todo=${todo:-${arg%%/*}}
		seen=
		while [ -n "$todo" ]; do
			read -r m todo <<<"$todo"
			case " $seen " in *" $m "*) continue ;; esac
			seen="$seen $m"
			echo "$dir/$m.tla"
			# By name anywhere, comments too: a module named on a continued EXTENDS line is still found.
			for t in "$dir"/*.tla; do
				t=$(basename "$t" .tla)
				[ "$t" = "$m" ] || ! grep -qw -- "$t" "$dir/$m.tla" || todo="$todo $t"
			done
		done
		echo "models/$arg"
	done
	exit 0
fi

version=1.7.4
sha256=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-$version.jar
if ! echo "$sha256  $jar" | shasum -a 256 -c --status 2>/dev/null; then
	mkdir -p "$(dirname "$jar")"
	curl -fsSL -o "$jar.tmp" "https://github.com/tlaplus/tlaplus/releases/download/v$version/tla2tools.jar"
	echo "$sha256  $jar.tmp" | shasum -a 256 -c --status || { echo "tla2tools.jar checksum mismatch" >&2; exit 1; }
	mv "$jar.tmp" "$jar"
fi

mode=${1:-ci}
shift || true
case $mode in
ci) limit=${CI_LIMIT:-600} ;;
deep) limit=${DEEP_LIMIT:-8100} ;;
heavy) limit=43200 ;;
sim) ;;
fetch) exit 0 ;;
*) echo "usage: $0 [ci|deep|heavy|sim|fetch] [model | model/config.cfg ...] | deps model/config.cfg ..." >&2; exit 2 ;;
esac
models=${*:-$(ls models)}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0

# tlc model cfg [flags...]: runs TLC under the time limit, leaving its output in $tmp/out and the
# seconds it took in $secs.
tlc() {
	local model=$1 cfg=$2
	shift 2
	local start=$SECONDS module
	module=$(sed -n 's/^\\\* module: *//p' "models/$model/$cfg" | head -1)
	# TLC unpacks its standard modules into java.io.tmpdir and deletes them on exit, so a shared one fails a parse beside it.
	mkdir -p "$tmp/java"
	(cd "models/$model" && perl -e 'alarm shift; exec @ARGV or die "exec $ARGV[0]: $!\n"' "$limit" \
		java -Xmx"${HEAP:-4g}" -Djava.io.tmpdir="$tmp/java" -XX:+UseParallelGC -cp "$jar" tlc2.TLC \
		-workers "${WORKERS:-4}" -metadir "$tmp/meta" -config "$cfg" "$@" "${module:-$model}.tla") \
		>"$tmp/out" 2>&1 && status=0 || status=$?
	secs=$((SECONDS - start))
	rm -rf "$tmp/meta" "$tmp/java"
	return $status
}

# checked cfg: the invariants and properties a configuration checks, one per line.
checked() {
	awk '/^(INVARIANTS?|PROPERT(Y|IES))/ { on = 1; next } /^[A-Z]/ { on = 0 } on && NF { print $1 }' "$1"
}

summary() {
	local depth states
	depth=$(sed -n 's/.*depth of the complete state graph search is \([0-9]*\).*/\1/p' "$tmp/out")
	states=$(sed -n 's/.* \([0-9]*\) distinct states found.*/\1/p' "$tmp/out" | tail -1)
	echo "depth ${depth:-?}, ${states:-?} distinct states, ${secs}s"
}

for arg in $models; do
	arg=${arg#models/}
	model=${arg%%/*}
	[ -f "models/$model/$model.tla" ] || { echo "FAIL $model: no models/$model/$model.tla"; failed=1; continue; }
	for kind in ci deep; do
		if ! compgen -G "models/$model/$kind*.cfg" >/dev/null; then
			echo "FAIL $model: no $kind configuration"
			failed=1
		fi
	done
	case $mode in
	ci | deep | heavy) cfgs=$(cd "models/$model" && ls "$mode"*.cfg 2>/dev/null || true) ;;
	sim) cfgs=$(cd "models/$model" && grep -L '^SPECIFICATION Fair' ci*.cfg 2>/dev/null || true) ;;
	esac
	negs=$(cd "models/$model" && ls neg-*.cfg 2>/dev/null || true)
	if [ "$arg" != "$model" ]; then
		cfgs=$(grep -Fx "${arg#*/}" <<<"$cfgs" || true)
		case ${arg#*/} in near-*.cfg) [ ! -f "models/$arg" ] || cfgs=${arg#*/} ;; esac
		negs=$(grep -Fx "${arg#*/}" <<<"$negs" || true)
		[ "$mode" = ci ] || negs=
		[ -n "$cfgs$negs" ] || { echo "FAIL $arg: not a $mode configuration"; failed=1; continue; }
	fi
	if [ "$mode" = sim ] && [ -n "$cfgs" ]; then
		limit=$((${SIM_SECONDS:-3600} / $(wc -l <<<"$cfgs")))
	fi
	for cfg in $cfgs; do
		if [ "$mode" = sim ]; then
			seed=$RANDOM$RANDOM
			if tlc "$model" "$cfg" -simulate -depth 100 -seed "$seed" || [ $status = 142 ]; then
				if ! grep -q "Error:" "$tmp/out"; then
					echo "ok   $model/$cfg: seed $seed, ${secs}s"
					continue
				fi
			fi
			echo "FAIL $model/$cfg: seed $seed, replay with -simulate -depth 100 -seed $seed"
		elif tlc "$model" "$cfg"; then
			echo "ok   $model/$cfg: $(summary)"
			continue
		elif [ $status = 142 ]; then
			case $mode in
			ci) fix="move its largest constant to deep" ;;
			deep) fix="move it to heavy" ;;
			heavy) fix="shrink it" ;;
			esac
			echo "FAIL $model/$cfg: over its ${limit}s budget; $fix"
		else
			echo "FAIL $model/$cfg: $(summary)"
		fi
		cat "$tmp/out"
		failed=1
	done
	[ "$mode" = ci ] || continue
	for cfg in $negs; do
		want=$(sed -n '1s/^\\\* expect: *//p' "models/$model/$cfg")
		if [ -z "$want" ]; then
			echo "FAIL $model/$cfg: first line must be \"\\* expect: <name>\""
			failed=1
		elif tlc "$model" "$cfg"; then
			echo "FAIL $model/$cfg: passed, but must violate $want"
			failed=1
		elif grep -Eq "(Invariant|Temporal property|Action property) $want (is|was) violated" "$tmp/out" ||
			{ grep -q "Temporal properties were violated" "$tmp/out" &&
				[ "$(checked "models/$model/$cfg")" = "$want" ]; }; then
			echo "ok   $model/$cfg: violates $want, ${secs}s"
		elif [ $status = 142 ]; then
			echo "FAIL $model/$cfg: over its ${limit}s budget before violating $want"
			cat "$tmp/out"
			failed=1
		else
			echo "FAIL $model/$cfg: did not violate $want"
			cat "$tmp/out"
			failed=1
		fi
	done
done
exit $failed
