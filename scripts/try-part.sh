#!/bin/bash
# One job's part of a command a try run splits across its jobs (try.yml), run from the root of the tree to check:
#   SHARD=0 SHARDS=3 scripts/try-part.sh 'go test -count=1 ./internal/...'
# The command is one shell line, with or without variables before it. go and scripts/gate-test.sh take the packages given
# as ./paths in turn, scripts/seeds.sh its share of every test's seeds (it reads SHARD and SHARDS itself), scripts/models.sh
# ci its share of the configurations, longest first to the part with the least of scripts/model-times.tsv so far, and any
# other command runs in the first part alone. A go test with -run fails when a package has no test it names. RS_WRAP, if set,
# runs the command (an rs-ci runner books its cpu in the Mac's ledger with it). The output of scripts/models.sh is also
# kept in MODELS_LOG, if set, for
#   scripts/try-part.sh --passes LOG 'scripts/models.sh ci epoch'
# which prints passes<SHARD>=, this part's elements of the matrix of try.yml's passes job (scripts/gate-plan.sh --passes of
# the tree) without their brackets, so the workflow can join the parts': nothing when LOG does not exist or the tree's
# gate-plan.sh predates it.
set -euo pipefail
if [ "${1:-}" = --passes ]; then
	log=${2:?usage: $0 --passes LOG COMMAND}
	[ -f "$log" ] && grep -q '^--passes)' scripts/gate-plan.sh || exit 0
	eval "set -- $3"
	passes=$(scripts/gate-plan.sh --passes "$log" "$@")
	passes=${passes#[}
	echo "passes${SHARD:-0}=${passes%]}"
	exit 0
fi
command=${1:?usage: SHARD=i SHARDS=n $0 COMMAND}
export SHARD=${SHARD:-0} SHARDS=${SHARDS:-1}
eval "set -- $command"
i=1
while [[ ${!i:-} == env || ${!i:-} == *=* ]]; do i=$((i + 1)); done
case ${!i:-} in
scripts/seeds.sh) ;;
go | scripts/gate-test.sh)
	[ "$SHARDS" = 1 ] || {
	args=() pkgs=()
	for a in "$@"; do
		if [[ $a == ./third_party/raft ]]; then
			# A module of its own, which go list ./... does not name.
			[ "$SHARD" != 0 ] || args+=("$a")
		elif [[ $a == ./* ]]; then pkgs+=("$a"); else args+=("$a"); fi
	done
	mine=
	[ ${#pkgs[@]} -eq 0 ] || mine=$(go list "${pkgs[@]}" | awk -v i="$SHARD" -v n="$SHARDS" '(NR - 1) % n == i')
	[ -n "$mine" ] || [ "$SHARD" = 0 ] || { echo "no package in this part"; exit 0; }
	# shellcheck disable=SC2086
	set -- "${args[@]}" $mine
	}
	;;
scripts/models.sh)
	mode=$((i + 1))
	if [ "$SHARDS" != 1 ] && [ "${!mode:-ci}" = ci ]; then
		cfgs=("${@:mode+1}")
		[ ${#cfgs[@]} -gt 0 ] || cfgs=(models/*/)
		# A model that is not there stays as named, for models.sh to fail.
		mine=$(export LC_ALL=C
		for c in "${cfgs[@]}"; do
			c=${c#models/} c=${c%/} all=
			[[ $c == */* ]] || all=$(compgen -G "models/$c/ci*.cfg" || true; compgen -G "models/$c/neg-*.cfg" || true)
			echo "${all:-$c}"
		done | sed 's|^models/||' | sort -u | awk -F'\t' 'NR == FNR { t[$1] = $2; next } { print ($1 in t ? t[$1] : 600) "\t" $1 }' scripts/model-times.tsv - |
			sort -t$'\t' -k1,1nr -k2 | awk -F'\t' -v i="$SHARD" -v n="$SHARDS" '{ m = 0; for (k = 1; k < n; k++) if (s[k] < s[m]) m = k
				s[m] += $1; if (m == i) print $2 } END { print "part " i ": about " s[i] + 0 " s by scripts/model-times.tsv" >"/dev/stderr" }')
		[ -n "$mine" ] || { echo "no configuration in this part"; exit 0; }
		# shellcheck disable=SC2086 # A configuration's path has no space.
		set -- "${@:1:i}" ci $mine
	else
		[ "$SHARD" = 0 ] || { echo "only the first part runs $command"; exit 0; }
	fi
	;;
*) [ "$SHARD" = 0 ] || { echo "only the first part runs $command"; exit 0; } ;;
esac
echo "part $SHARD of $SHARDS: $*"
case ${!i:-}" $* " in
scripts/models.sh*) "$(dirname "$0")/models-fetch.sh"; ${RS_WRAP:-} env "$@" | tee "${MODELS_LOG:-/dev/null}" ;;
go\ *" -run"*)
	${RS_WRAP:-} env "$@" 2>&1 | awk '/no tests to run/ { n = 1 } { print; fflush() } END { if (n) print "a package has no test the -run filter names"; exit n }' ;;
*) ${RS_WRAP:-} env "$@" ;;
esac
# scripts/dev/boxrun.sh takes a hosted run as passed only by this line.
echo "part $SHARD of $SHARDS passed"
