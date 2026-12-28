#!/bin/bash
# Checks that the gate's two stages (scripts/gate-plan.sh's STAGE) are the gate's whole plan, each unit of work once, and that
# gate.yml runs and judges both; on this tree, with GitHub, the SYS-2 and the clock stubbed and nothing fetched.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail() { echo "gate-stages-test: $*" >&2; exit 1; }
mkdir "$tmp/bin" "$tmp/deps"
export BASH_ENV=$PWD/scripts/gate-plan-memo.sh DEPS_MEMO=$tmp/deps
# gh lists the cached passes in passed, and no run or job; with LONG set, a seed-times artifact by which every seeded test takes 80 minutes.
cat >"$tmp/bin/gh" <<GH
#!/bin/bash
case "\$1 \$2" in
"cache "*) exec cat "$tmp/passed" ;;
*/artifacts*) [ -z "\${LONG:-}" ] || echo 1 ;;
"run download") sed -n '/^tests="\$/,/^"\$/p' scripts/seeds.sh | awk -v OFS='\t' 'NF == 3 { print \$1, \$2, 4800 }' | { mkdir -p "\$7"; cat >"\$7/seed-times.tsv"; } ;;
esac
GH
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/systemctl"
printf '#!/bin/sh\ncase "$*" in *%%s) echo 1000300 ;; *%%w) echo 3 ;; *) echo 1200 ;; esac\n' >"$tmp/bin/date"
printf '#!/bin/sh\n[ "$1" != fetch ] || exit 1\nexec %s "$@"\n' "$(command -v git)" >"$tmp/bin/git"
chmod +x "$tmp"/bin/*
export PATH="$tmp/bin:$PATH" MAC_RUNNERS=2@1000000 SYS2_LOAD=0 GH_REPO=o/r GITHUB_SHA=0123456789abff

# What the changes job lists (gate-changes.sh --jobs), with what plan adds to it from that, against the plan with no STAGE.
# stages WHAT CODE CONFORM EVENT PATH...
stages() {
	local what=$1 dir=$tmp/${1// /-} lists one two whole both
	mkdir -p "$dir"
	export CODE=$2 CONFORM=$3 EVENT=$4
	shift 4
	printf '%s\n' "$@" >"$dir/changed"
	: >"$dir/seeds.diff"
	export CHANGED_FILE=$dir/changed SEEDS_DIFF=$dir/seeds.diff
	units() { jq -r '.[] | if type == "string" then "test " + . elif .mode then "conform \(.mode) \(.part)" elif .units then .units | split("\n")[] | "seeds " + .
		else [(.configs | split(" ")), (.keys | fromjson)] | transpose[] | "model " + join(" ") end' | sort; }
	lists=$(scripts/gate-changes.sh --jobs "$dir")
	list() { sed -n "s/^$1=//p" <<<"$lists"; }
	one=$(for l in seeds models sweeps; do list $l; done | units)
	two=$({ list tests; list plants; list moreseeds; STAGE=2 TESTS=$(list tests) SEEDS=$(list seedload) DONE=$(list models) scripts/gate-plan.sh; } | units)
	whole=$({ if [ "$CODE" = true ]; then scripts/gate-plan.sh --tests; SEED_TIMES=$dir/seed-times.tsv scripts/gate-plan.sh --seeds; fi; scripts/gate-plan.sh --conform; scripts/gate-plan.sh; } | units)
	both=$(printf '%s\n%s\n' "$one" "$two" | grep . | sort || true)
	[ "$both" = "$whole" ] && [ -z "$(uniq -d <<<"$both" | grep . || true)" ] ||
		fail "stages, $what: not the whole plan once: $(diff <(echo "$both") <(echo "$whole") | grep '^[<>]' | head -3)"
	# What the two hold: kinds() of each.
	kinds() { cut -d' ' -f1 <<<"$1" | sort -u | paste -s -d' ' -; }
	echo "$(kinds "$one") | $(kinds "$two")" >"$dir/kinds"
	[ -z "$(awk 'NR == FNR { s[$1] = $2; next } $1 == "model" && !($2 in s && s[$2] <= 120)' scripts/model-times.tsv - <<<"$one")" ] ||
		fail "stages, $what: stage 1 checks a configuration of over 120 s"
	list moreseeds | wc -c >"$dir/bytes"
	# The gate runs no seeds but its tests' own ranges: a unit with a first seed and a count would be random ones.
	[ -z "$(printf '%s\n' "$whole" | awk '$1 == "seeds" && NF > 5')" ] || fail "stages, $what: a unit of seeds of its own: $(awk '$1 == "seeds" && NF > 5' <<<"$whole" | head -1)"
}
# Every third pass is cached; the cases run side by side.
: >"$tmp/passed"
(EVENT=pull_request RECHECK=true scripts/gate-plan.sh | jq -r '.[].keys | fromjson[]' | awk 'NR % 3 == 0') >"$tmp/third" && mv "$tmp/third" "$tmp/passed"
pids=
(stages "a protocol package" true true push internal/node/node.go internal/meta/meta.go) & pids+=" $!"
# With seeded tests so long, and so in so many parts, that stage 2's list is past the 128 KiB Linux takes in one environment variable.
(export LONG=1; stages "a pull request of go.mod" true true pull_request go.mod internal/lease/lease.go) & pids+=" $!"
(stages "a document" false false push docs/design/x.md) & pids+=" $!"
for p in $pids; do wait "$p" || exit 1; done
got=$(cat "$tmp"/*/kinds)
[ "$got" = $'model | model\nconform model seeds | conform model seeds test\nconform model seeds | conform model seeds test' ] ||
	fail "what the stages of a document, a protocol package and go.mod hold: $got"
bytes=$(cat "$tmp/a-pull-request-of-go.mod/bytes")
((bytes > 200000)) || fail "the long list of seeds has $bytes bytes, want over 200,000"
# The first job judges every job of stage 1 and the gate job every one of both; each job runs the list its stage planned.
judged() {
	awk -v job="$1" '/^  [a-z-]+:$/ { m = $1 == job ":"; next } !m { next }
		/^    needs:/ { sub(/^    needs: */, ""); gsub(/[][,]/, ""); print "needs", $0 }
		/^          JOBS: \|$/ { b = 1; next } b && /^            / { l = l " " $1; if ($2 != "${{" || $3 != "needs." $1 ".result") l = l "?"; next } { b = 0 }
		END { print "judges" l }' .github/workflows/gate.yml | sed 's/^[a-z]* //'
}
stage1="changes lint seeds models conform"
[ "$(judged first | sort -u)" = "$stage1" ] && [ "$(judged gate | sort -u)" = "$stage1 first test more-seeds plan more-models plants" ] ||
	fail "gate.yml's first or gate job does not judge every job it needs: $(judged first; judged gate)"
[ "$(sed -n '/^jobs:/,$s/^  \([a-z-]*\):$/\1/p' .github/workflows/gate.yml | grep -vxE 'wait|gate' | sort)" = "$(judged gate | head -1 | tr ' ' '\n' | sort)" ] ||
	fail "a job of gate.yml the gate job does not judge"
got=$(awk '/^  [a-z-]+:$/ { j = substr($1, 1, length($1) - 1) } /fromJSON\(needs\./ || /^      traces:/ { match($0, /needs\.[a-z]+\.outputs\.[a-z]+/); print j, substr($0, RSTART + 6, RLENGTH - 6) }' .github/workflows/gate.yml | sort)
want="conform changes.outputs.sweeps,models changes.outputs.models,more-models plan.outputs.models,more-seeds changes.outputs.moreseeds,plants changes.outputs.plants,seeds changes.outputs.seeds,test changes.outputs.tests"
[ "$(paste -s -d, - <<<"$got")" = "$want" ] || fail "gate.yml's jobs run the lists $got, want $want"
# Each verdict lets a job be skipped only when the very list it runs is empty.
excused() {
	awk -v job="$1" '/^  [a-z-]+:$/ { m = $1 == job ":"; next } m && /^            [a-z-]+ \$/ && NF > 4 {
		print $1, substr($6, 7) (NF == 9 && $7 $8 $9 == "==\047[]\047}}" ? "" : " ?") }' .github/workflows/gate.yml | sort
}
[ "$(excused gate)" = "$got" ] && [ "$(excused first)" = "$(grep -E "^(${stage1// /|}) " <<<"$got")" ] ||
	fail "gate.yml's first or gate job excuses a skipped job by another list than it runs: $(excused first; excused gate)"
sed -n '/^  plan:$/,/^  [a-z-]*:$/p' .github/workflows/gate.yml | grep -qxF '          DONE: ${{ needs.changes.outputs.models }}' ||
	fail "gate.yml's plan job is not told what stage 1 checks"
echo "gate-stages-test: ok"
