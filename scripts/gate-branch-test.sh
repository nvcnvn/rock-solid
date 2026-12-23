#!/bin/bash
# Checks what scripts/gate-branch.sh --plan picks for known commits of main's history.
set -euo pipefail
cd "$(dirname "$0")/.."
unset WORKERS HEAP CI_LIMIT # boxrun.sh sets them, and gate-plan.sh --passes counts a pass by them
XDG_CACHE_HOME=$(mktemp -d)
export XDG_CACHE_HOME HOSTED_JOBS=20 RS_DEV_CLOUD=
trap 'rm -rf "$XDG_CACHE_HOME"' EXIT

# expect COMMIT WHAT STEPS: the plan's run lines name exactly STEPS, and each grep -E pattern after them matches the plan.
expect() {
	local commit=$1 what=$2 steps=$3 got
	shift 3
	plan=$(scripts/gate-branch.sh --plan "$commit")
	got=$(sed -n 's/^run  \([^:]*\):.*/\1/p' <<<"$plan" | paste -s -d ' ' -)
	[ "$got" = "$steps" ] || { echo "gate-branch-test: $what: runs \"$got\", want \"$steps\"" >&2; exit 1; }
	for p in "$@"; do
		grep -qE -- "$p" <<<"$plan" || { echo "gate-branch-test: $what: no \"$p\" in: $plan" >&2; exit 1; }
	done
}

expect 60bb08f "a docs-only commit" "lint" "MODEL_GATE_BASE=$(git rev-parse 60bb08f^) scripts/lint.sh$"
expect 1c029ed "a voters-only model commit" "models-voters lint"
# lint --full only under --full: --merge and a go.mod change widen the tests, not lint.
for f in --full --merge; do
	got=$(scripts/gate-branch.sh --plan $f 60bb08f | sed -n 's/^run  lint: MODEL_GATE_BASE=[0-9a-f]* //p')
	want="scripts/lint.sh"; [ "$f" = --merge ] || want="scripts/lint.sh --full"
	[ "$got" = "$want" ] || { echo "gate-branch-test: $f: lint runs \"$got\", want \"$want\"" >&2; exit 1; }
done
expect d5792d8 "a test of internal/meta" "go-test seeds linux-test lint" "go-test: .*/internal/meta( |$)" "seeds: .*TestTxnsMatchTheOracle" \
	"linux-test: .* -e TEST_P=1 .* scripts/gate-test.sh [^ ]*/cmd/rock-solid [^ ]*/internal/driver/tcp$"
expect 579776c "the voter model with internal/meta" "models-sessions models-voters go-test seeds linux-test lint" "go-test: .*/internal/meta( |$)"
expect bc531d7 "a Linux-only test of internal/driver/uring" "go-test seeds linux-test lint" \
	"linux-test: .*--security-opt seccomp=unconfined .*golang:$(git show bc531d7:go.mod | sed -n "s/^toolchain go//p") scripts/gate-test.sh [^ ]*/internal/driver/uring$"
RS_GATE_NO_LINUX=1 expect bc531d7 "the same with RS_GATE_NO_LINUX=1" "go-test seeds lint" "^skip linux-test: by operator"
# A change to scripts/models.sh checks every model, each keyed on its tree and models.sh.
plan=$(scripts/gate-branch.sh --plan dae4f3bcd)
for m in $(git ls-tree --name-only dae4f3bcd:models/ | while read -r m; do [ "$(git cat-file -t "dae4f3bcd:models/$m")" != tree ] || echo "$m"; done); do
	grep -q "^run  models-$m: .*gate-pass/$m-$(git rev-parse "dae4f3bcd:models/$m")-$(git rev-parse dae4f3bcd:scripts/models.sh)\$" <<<"$plan" ||
		{ echo "gate-branch-test: a change to scripts/models.sh: no models-$m keyed on models.sh in: $plan" >&2; exit 1; }
done

# The gate's model plan (scripts/gate-plan.sh) on this tree, with gh, systemctl and date stubbed:
# gh lists the cached passes in $XDG_CACHE_HOME/passed (or, through the plan's filter, passed.json), the runs in runs-<status>.json (gate runs in
# gate-runs-<status>.json, a conform workflow's in runs-<file>.json) and a run's jobs in jobs-<id>.json,
# through the plan's own filters; systemctl answers SYS2_UP, date says NOW, DOW (default 3) for +%w, or
# 1000300 for +%s.
mkdir -p "$XDG_CACHE_HOME/bin"
cat >"$XDG_CACHE_HOME/bin/gh" <<'EOF'
#!/bin/bash
[ "$1" != cache ] || [ -f "$XDG_CACHE_HOME/passed.json" ] || exec cat "$XDG_CACHE_HOME/passed"
[ "$1 $2" != "run download" ] || { mkdir -p "$7"; exec cp "$XDG_CACHE_HOME/artifact-$3" "$7/seed-times.tsv"; }
f= g= q=.
[ "$1" != cache ] || f=$XDG_CACHE_HOME/passed.json
while [ $# -gt 0 ]; do
	case $1 in
	--workflow) case $2 in gate.yml) g=gate- ;; conform*.yml) f=$XDG_CACHE_HOME/runs-$2.json ;; *) exit 0 ;; esac ;;
	--status) f=$XDG_CACHE_HOME/${g}runs-$2.json ;;
	repos/*/logs) exec cat "$XDG_CACHE_HOME/log-$(cut -d/ -f6 <<<"$1")" ;;
	repos/*/artifacts*) f=$XDG_CACHE_HOME/artifacts.json ;;
	repos/*) f=$XDG_CACHE_HOME/jobs-$(cut -d/ -f6 <<<"$1").json ;;
	-q) q=$2 ;;
	esac
	shift
done
[ ! -f "$f" ] || jq -r "$q" "$f"
EOF
printf '#!/bin/sh\n[ "$SYS2_UP" = yes ]\n' >"$XDG_CACHE_HOME/bin/systemctl"
printf '#!/bin/sh\ncase "$*" in *%%s) echo 1000300 ;; *%%w) echo "${DOW:-3}" ;; *) echo "$NOW" ;; esac\n' >"$XDG_CACHE_HOME/bin/date"
chmod +x "$XDG_CACHE_HOME"/bin/*
: >"$XDG_CACHE_HOME/passed"
configs=$(cd models && ls -- */ci*.cfg */neg-*.cfg | grep -c .)
# plan WHAT RUNNERS [VAR=VALUE...]: the plan holds every configuration once, on exactly RUNNERS; gp names another
# tree's gate-plan.sh.
plan() {
	local what=$1 want=$2 got
	shift 2
	jobs=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r "$@" "${gp:-scripts/gate-plan.sh}")
	got=$(jq -r '[.[].runner] | unique | join(" ")' <<<"$jobs")
	[ "$got" = "$want" ] || { echo "gate-branch-test: plan, $what: runners \"$got\", want \"$want\"" >&2; exit 1; }
	[ "$(jq '[.[].configs | split(" ")[]] | length' <<<"$jobs")" = "$configs" ] || { echo "gate-branch-test: plan, $what: not every configuration once" >&2; exit 1; }
}
plan "a pull request" "hosted" EVENT=pull_request
plan "the Mac down" "hosted sys2" MAC_RUNNERS=
plan "the Mac's heartbeat 10 minutes old" "hosted sys2" MAC_RUNNERS=2@999700
plan "sys2's service down" "hosted rs-mac" SYS2_UP=no
# A sys2 job yields work.slice to the box's other work: it keeps a hosted runner's speed beside a load of 6, not more.
plan "the box's load at 6.5" "hosted rs-mac" SYS2_LOAD=6.5
plan "the box's load at 5.5" "hosted rs-mac sys2" SYS2_LOAD=5.5
plan "the hour before the nightly conform" "hosted rs-mac" NOW=1700
plan "a minute past the nightly conform's cron" "hosted rs-mac sys2" NOW=1748
# conform-explore fires Wednesday and Saturday at 02:47 +07, Tuesday and Friday at 19:47 UTC.
plan "the hour before conform-explore, a Tuesday" "hosted rs-mac" NOW=1900 DOW=2
plan "the hour before conform-explore, a Friday" "hosted rs-mac" NOW=1850 DOW=5
plan "that hour on a Wednesday, the Saigon day it fires" "hosted rs-mac sys2" NOW=1900 DOW=3
plan "that hour on a Saturday" "hosted rs-mac sys2" NOW=1900 DOW=6
for w in conform conform-explore; do
	echo '[{"status":"queued"}]' >"$XDG_CACHE_HOME/runs-$w.yml.json"
	plan "a $w run queued" "hosted rs-mac"
	rm "$XDG_CACHE_HOME/runs-$w.yml.json"
done
plan "Mac and sys2 up" "hosted rs-mac sys2"
idle=$jobs
# A tool failing inside keys fails the plan: a short or empty list of configurations would skip their checks.
for t in ls perl; do
	mkdir -p "$XDG_CACHE_HOME/no-$t"
	printf '#!/bin/sh\nexit 1\n' >"$XDG_CACHE_HOME/no-$t/$t"
	chmod +x "$XDG_CACHE_HOME/no-$t/$t"
	! env PATH="$XDG_CACHE_HOME/no-$t:$XDG_CACHE_HOME/bin:$PATH" EVENT=push SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r scripts/gate-plan.sh >/dev/null 2>&1 ||
		{ echo "gate-branch-test: plan with $t failing: passed" >&2; exit 1; }
done
# Which way a change of the runners' load tips the self-hosted share is a property of the greedy packing over a
# given set of times, which any row of scripts/model-times.tsv can flip (two rows did, 12-11): the comparisons of
# self-hosted seconds plan a fixed tree of their own, 40 configurations of 290 s, 4 test jobs (gate-plan.sh's) and 8
# conform ones.
fixed=$XDG_CACHE_HOME/fixed
mkdir -p "$fixed/scripts" "$fixed/models/m" "$fixed/.github/workflows"
cp scripts/gate-plan.sh scripts/models.sh "$fixed/scripts"
echo "inputs.scripted && '[{},{},{},{},{},{},{},{}]'" >"$fixed/.github/workflows/conform.yml"
: >"$fixed/models/m/m.tla"
for i in $(seq 40); do
	c=m/$([ "$i" = 1 ] && echo neg || echo ci)-$i.cfg
	: >"$fixed/models/$c"
	printf '%s\t290\n' "$c"
done >"$fixed/scripts/model-times.tsv"
# fplan WHAT [VAR=VALUE...]: plan on the fixed tree.
fplan() { configs=40 gp=$fixed/scripts/gate-plan.sh plan "$1" "hosted rs-mac sys2" "${@:2}"; }
fplan "Mac and sys2 up, fixed tree"
fidle=$jobs
# selfsecs JOBS: the seconds of the configurations the fixed tree's JOBS gives the self-hosted runners.
selfsecs() {
	jq -Rn --argjson jobs "$1" '[inputs | split("\t") | {key: .[0], value: (.[1] | tonumber)}]
		| from_entries as $t | [$jobs[] | select(.runner != "hosted") | .configs | split(" ")[] | $t[.]] | add' <"$fixed/scripts/model-times.tsv"
}
# 12-09: the conform jobs of an epoch.tla change held 8 of the 20 hosted runners for 7 to 17 minutes, which the plan
# left out, and hosted model jobs queued 46 minutes while the Macs idled: they give the self-hosted runners more.
fplan "the gate's conform jobs" CONFORM=true
[ "$(selfsecs "$jobs")" -gt "$(selfsecs "$fidle")" ] ||
	{ echo "gate-branch-test: plan with the gate's conform jobs: no more self-hosted work than without" >&2; exit 1; }
# A change with no Go code runs no test jobs, so their hosted runners take model jobs: less self-hosted work.
fplan "no Go change" CODE=false
[ "$(selfsecs "$jobs")" -lt "$(selfsecs "$fidle")" ] ||
	{ echo "gate-branch-test: plan with CODE=false: no less self-hosted work than with the test jobs" >&2; exit 1; }
# A change reaching one test job's packages runs that job alone: the others' hosted runners take model jobs.
fplan "one test job" TESTS='["rest"]'
[ "$(selfsecs "$jobs")" -lt "$(selfsecs "$fidle")" ] ||
	{ echo "gate-branch-test: plan with TESTS=[rest]: no less self-hosted work than with the four test jobs" >&2; exit 1; }
# 12-24: a change of epoch.tla planned 258 model jobs, and GitHub starts none of a matrix of more than 256.
many=$XDG_CACHE_HOME/many
cp -R "$fixed" "$many"
for i in $(seq 41 300); do
	: >"$many/models/m/ci-$i.cfg"
	printf 'm/ci-%s.cfg\t290\n' "$i"
done >>"$many/scripts/model-times.tsv"
configs=300 gp=$many/scripts/gate-plan.sh plan "300 configurations of 290 s" "hosted rs-mac sys2"
[ "$(jq length <<<"$jobs")" -le 256 ] || { echo "gate-branch-test: plan of 300 configurations: $(jq length <<<"$jobs") jobs, more than one matrix takes" >&2; exit 1; }
# --seeds: each test of seeds.sh's list split into parts 0/k to k-1/k for one k, each part in one job,
# so the jobs run every seed once; rs-mac takes jobs only while the Mac is up and never on a pull
# request; with conform, the gate's hosted jobs stay within 20.
seedsplan() {
	local what=$1 want=$2 got
	shift 2
	seeds=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r "$@" scripts/gate-plan.sh --seeds)
	got=$(jq -r '[.[].runner] | unique | join(" ")' <<<"$seeds")
	[ "$got" = "$want" ] || { echo "gate-branch-test: --seeds, $what: runners \"$got\", want \"$want\"" >&2; exit 1; }
	got=$(jq -r '.[].units' <<<"$seeds" | awk '{ split($3, p, "/"); k[$1 " " $2] = k[$1 " " $2] " " p[2]; seen[$1 " " $2 " " $3]++ }
		END { for (t in k) { n = split(k[t], a, " "); ok = 1; for (i = 1; i <= n; i++) ok = ok && a[i] == n && seen[t " " (i - 1) "/" n] == 1; print t, (ok ? "once" : "not once") } }' | sort)
	got=$(diff <(echo "$got") <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $1, $2, "once" }' | sort) | grep '^[<>]' | head -3) || true
	[ -z "$got" ] || { echo "gate-branch-test: --seeds, $what: not every seed once: $got" >&2; exit 1; }
}
seedsplan "a pull request" "hosted" EVENT=pull_request
seedsplan "the Mac down" "hosted sys2" MAC_RUNNERS=
seedsplan "the box's load at 6.5" "hosted rs-mac" SYS2_LOAD=6.5
seedsplan "the Mac's heartbeat 10 minutes old" "hosted sys2" MAC_RUNNERS=2@999700
seedsplan "the Mac up, with conform" "hosted rs-mac sys2" CONFORM=true
[ $(($(jq '[.[] | select(.runner == "hosted")] | length' <<<"$seeds") + $(scripts/gate-plan.sh --tests | jq length) +
	$(grep -o "inputs.scripted && '\[[^']*'" .github/workflows/conform.yml | grep -o '{' | grep -c .))) -le 20 ] ||
	{ echo "gate-branch-test: --seeds with conform: over 20 hosted jobs" >&2; exit 1; }
seedsplan "the Mac up" "hosted rs-mac sys2"
idleseeds=$seeds idlemac=$(jq '[.[] | select(.runner == "rs-mac") | .units | split("\n")[]] | length' <<<"$seeds")
# A Mac job's parts, by their hosted seconds in scripts/seed-times.tsv, end by the hosted jobs' at 2.06 times a hosted
# process's speed, the slowest a well Mac ran.
got=$(jq -r '.[] | .name as $n | .runner as $r | .units | split("\n")[] | "\($n)\t\($r)\t\(.)"' <<<"$seeds" |
	awk -F'\t' 'NR == FNR { t[$1 " " $2] = $3; next } { split($3, u, " "); split(u[3], k, "/"); s = (u[1] " " u[2]) in t ? t[u[1] " " u[2]] : 600
		load[$1] += s / k[2]; mac[$1] = $2 == "rs-mac" } END { for (j in load) if (mac[j]) m = load[j] / 2.06 > m ? load[j] / 2.06 : m; else h = load[j] > h ? load[j] : h
		printf "%d %d\n", m / 4, h / 4 }' scripts/seed-times.tsv -)
read -r macend hostedend <<<"$got"
[ "$macend" -gt 0 ] && [ "$macend" -le "$hostedend" ] ||
	{ echo "gate-branch-test: --seeds, the Mac up: its slowest well run ends a job at ${macend} s, after the hosted jobs' ${hostedend} s" >&2; exit 1; }
# The hosted jobs are as many as take about 600 s each: the count counts the Mac at the rate the packing gives it.
[ "$(jq '[.[] | select(.runner == "hosted") | .secs] | max' <<<"$seeds")" -le 630 ] ||
	{ echo "gate-branch-test: --seeds, the Mac up: a hosted job over 630 s, not about 600" >&2; exit 1; }
# --seeds with CHANGED_FILE: only the seeded packages the change reaches, and every one on a change it can't classify.
# reachplan WHAT PACKAGES PATH...: the plan for a change of PATHs runs exactly PACKAGES' seeded tests ("all": the list's).
every=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $1 }' | sort -u | paste -s -d ' ' -)
reachplan() {
	local what=$1 want=$2 got
	shift 2
	printf '%s\n' "$@" >"$XDG_CACHE_HOME/changed"
	[ "$want" != all ] || want=$every
	got=$(env PATH="${PATH_FIRST:-}$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r \
		CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds | jq -r '[.[].units | split("\n")[] | split(" ")[0]] | unique | join(" ")')
	[ "$got" = "$want" ] || { echo "gate-branch-test: --seeds, $what: packages \"$got\", want \"$want\"" >&2; exit 1; }
}
reachplan "a change to the toy simulator" "internal/sim internal/sim/toy" internal/sim/toy/toy.go
reachplan "a change no seeded test's binary holds" "" tools/specmut/main.go
reachplan "a file cmd/rock-solid embeds" "cmd/rock-solid" cmd/rock-solid/ui/app.js
reachplan "a file under docs/operator, which cmd/rock-solid's tests read" "cmd/rock-solid" docs/operator/x.md
reachplan "cmd/rock-solid's testdata, which internal/node's tests read" "cmd/rock-solid internal/node" cmd/rock-solid/testdata/operator/x.json
reachplan "a design page" "" docs/design/x.md
reachplan "a root .md file, a script and a workflow" "" README.md scripts/lint.sh .github/workflows/sweep.yml
for f in go.mod go.sum scripts/seeds.sh .github/workflows/gate.yml scripts/gate-plan.sh scripts/gate-changes.sh scripts/gate-test.sh; do
	reachplan "$f changed" all "$f" internal/sim/toy/toy.go
done
reachplan "a .go file outside every package" all internal/nowhere/x.go
reachplan "a file under internal/ no package embeds or keeps in testdata" all internal/ops/x.json
reachplan "a file internal/ops's tests embed, which no seeded test's binary holds" "" internal/ops/status-v1.schema.json
reachplan "a test of the toy simulator, which internal/sim's binary lacks" "internal/sim/toy" internal/sim/toy/toy_test.go
reachplan "an empty change list" all ""
# A path the plan can't classify reaches every package: git quotes a name with a byte past ASCII, so it ends in a quote
# and starts with one; go.work replaces a dependency or sets a godebug for every test binary, as go.mod does.
reachplan "a .go file whose name git quotes" all '"internal/core/\303\251.go"'
reachplan "go.work changed" all go.work
reachplan "go.work.sum changed" all go.work.sum
mkdir -p "$XDG_CACHE_HOME/nogo"
printf '#!/bin/sh\nexit 1\n' >"$XDG_CACHE_HOME/nogo/go"
chmod +x "$XDG_CACHE_HOME/nogo/go"
PATH_FIRST=$XDG_CACHE_HOME/nogo: reachplan "go list failing" all internal/sim/toy/toy.go
# A change that deletes a seeded package's last test file leaves it no test binary in go list's output, and a test
# on seeds.sh's list that no longer exists: its seeds job must run and fail. This go lists as if internal/sim/toy had
# no test file.
mkdir -p "$XDG_CACHE_HOME/notest"
cat >"$XDG_CACHE_HOME/notest/go" <<GO
#!/bin/sh
[ "\$1 \$2" = "list -json" ] || exec $(command -v go) "\$@"
$(command -v go) "\$@" | jq -c 'select(.ImportPath | contains("internal/sim/toy.test") | not)'
GO
chmod +x "$XDG_CACHE_HOME/notest/go"
echo internal/sim/toy/toy_test.go >"$XDG_CACHE_HOME/changed"
got=$(env PATH="$XDG_CACHE_HOME/notest:$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r \
	CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds | jq -r '[.[].units | split("\n")[] | split(" ")[0]] | unique | join(" ")')
[[ " $got " == *" internal/sim/toy "* ]] ||
	{ echo "gate-branch-test: --seeds, a seeded package left with no test file: packages \"$got\" lack internal/sim/toy" >&2; exit 1; }
# A line of seeds.sh's list that the change adds or removes reaches its own package; any other line of it, or no
# SEEDS_DIFF, every package.
printf '%s\n' '--- a/scripts/seeds.sh' '+++ b/scripts/seeds.sh' '@@ -3 +3 @@' "-$(grep -m1 '^internal/lease ' scripts/seeds.sh | sed 's/[0-9]*$/1/')" \
	"+$(grep -m1 '^internal/lease ' scripts/seeds.sh)" '@@ -9,0 +10 @@' '-internal/gone TestGone 5' >"$XDG_CACHE_HOME/seeds.diff"
SEEDS_DIFF=$XDG_CACHE_HOME/seeds.diff reachplan "two lines of seeds.sh's list" "internal/lease" scripts/seeds.sh
echo '+GOMEMLIMIT=${GOMEMLIMIT:-2GiB}' >>"$XDG_CACHE_HOME/seeds.diff"
SEEDS_DIFF=$XDG_CACHE_HOME/seeds.diff reachplan "a line of seeds.sh off its list" all scripts/seeds.sh
printf '%s\n' '@@ -3 +3 @@' '+internal/lease TestNotInTheList 5' >"$XDG_CACHE_HOME/seeds.diff"
SEEDS_DIFF=$XDG_CACHE_HOME/seeds.diff reachplan "an added line that is not the list's" all scripts/seeds.sh
# A test of a package the change touches, a file in its directory or its testdata, runs fresh seeds as well: as many as
# its seconds in seed-times.tsv say take FRESH_SECS (600 s), at least its own count, from the first seed of range 2^31 +
# the commit's first 12 hex digits mod 2^20, each once; one the change only reaches runs none.
# freshplan WHAT SHA RANGE PACKAGES PATH...: the plan's units with a fifth word start at RANGE times the test's count and
# hold every seed of exactly PACKAGES' tests once, as many as the budget says.
freshplan() {
	local what=$1 sha=$2 want=$3 pkgs=$4 units got
	shift 4
	printf '%s\n' "$@" >"$XDG_CACHE_HOME/changed"
	units=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r GITHUB_SHA=$sha \
		CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds | jq -r '.[].units' | awk 'NF == 5')
	got=$(awk 'NR == FNR { if (NF == 3) n[$2] = $3; next } NF { print $4 / n[$2] }' <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) - <<<"$units" |
		sort -u | paste -s -d ' ' -)
	[ "$got" = "$want" ] || { echo "gate-branch-test: --seeds, $what: fresh ranges \"$got\", want \"$want\"" >&2; exit 1; }
	got=$(awk 'NF { split($3, p, "/"); k[$1 " " $2 " " $5] = k[$1 " " $2 " " $5] " " p[2]; seen[$1 " " $2 " " $5 " " $3]++ }
		END { for (t in k) { n = split(k[t], a, " "); ok = 1; for (i = 1; i <= n; i++) ok = ok && a[i] == n && seen[t " " (i - 1) "/" n] == 1; print t, (ok ? "once" : "not once") } }' <<<"$units" | sort)
	got=$(diff <(grep . <<<"$got" || true) <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk -v p=" $pkgs " 'NF == 3 && index(p, " " $1 " ")' |
		awk 'NR == FNR { s[$1 " " $2] = $3; next } { t = s[$1 " " $2]; t = t == "" ? 600 : t > 0 ? t : 1; print $1, $2, (t < 600 ? int($3 * 600 / t) : $3), "once" }' scripts/seed-times.tsv - | sort) |
		grep '^[<>]' | head -3) || true
	[ -z "$got" ] || { echo "gate-branch-test: --seeds, $what: fresh seeds not the budget's of $pkgs once each: $got" >&2; exit 1; }
}
freshplan "a change to the toy simulator" 000000000000ab 2147483648 internal/sim/toy internal/sim/toy/toy.go
freshplan "cmd/rock-solid's testdata" ffffffffffff00 2148532223 cmd/rock-solid cmd/rock-solid/testdata/operator/x.json
freshplan "go.mod and internal/lease" 0123456789abff 2147977643 internal/lease go.mod internal/lease/lease.go
freshplan "a design page" 0123456789abff "" "" docs/design/x.md
# Each job starts the units of the packages the change touches or whose tests import one (internal/node's import
# internal/fsclient), their own seeds before fresh ones, then the rest it reaches (none here).
printf '%s\n' internal/fsclient/writeback.go >"$XDG_CACHE_HOME/changed"
seeds=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r GITHUB_SHA=00000000000001 \
	GITHUB_STEP_SUMMARY="$XDG_CACHE_HOME/summary" CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds)
near=$(sed -n 's/^seeded packages whose units start first in their jobs: //p' "$XDG_CACHE_HOME/summary")
got=$(jq -r '.[].units + "\n"' <<<"$seeds" | awk -v near=" $near " '
	!NF { c = 0; next }
	{ k = index(near, " " $1 " ") ? (NF == 5 ? 1 : 0) : 2; if (k < c) print "class", k, "after", c ":", $0; c = k; n[k]++ }
	END { print n[0] + 0, n[1] + 0, n[2] + 0 }')
[[ " $near " == *" internal/fsclient "* && " $near " == *" internal/node "* && $got != *after* && $got != "0 "* && $got != *" 0 "* ]] ||
	{ echo "gate-branch-test: --seeds, a change to internal/fsclient: near \"$near\", order: $got" >&2; exit 1; }
# --tests: the test jobs holding a package the change reaches, every one on a change reached() can't classify;
# rest when scripts/raft-tests.sh, which its job runs, changes. --rest and the named jobs are go list's packages once.
testplan() {
	local what=$1 want=$2 got
	shift 2
	printf '%s\n' "$@" >"$XDG_CACHE_HOME/changed"
	got=$(CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --tests | jq -r 'join(", ")')
	[ "$got" = "$want" ] || { echo "gate-branch-test: --tests, $what: jobs \"$got\", want \"$want\"" >&2; exit 1; }
}
alljobs="./internal/chunkstore, ./cmd/rock-solid, ./internal/lsm ./internal/fsclient, rest"
testplan "a change to the toy simulator" rest internal/sim/toy/toy.go
testplan "a file cmd/rock-solid embeds" ./cmd/rock-solid cmd/rock-solid/ui/app.js
testplan "a blog, which cmd/rock-solid's tests read by filepath.Join" ./cmd/rock-solid blogs/x.md
testplan "a design page, which internal/ops's tests read" rest docs/design/x.md
testplan "scripts/raft-tests.sh" rest scripts/raft-tests.sh
testplan "a file internal/ops's tests embed" rest internal/ops/status-v1.schema.json
testplan "a script no test reads" "" scripts/lint.sh
testplan "a test of cmd/rock-solid, a seeded package internal/sim/seeds parses" "./cmd/rock-solid, rest" cmd/rock-solid/x_test.go
testplan "internal/core, which every job's packages hold" "$alljobs" internal/core/pool.go
testplan "go.mod" "$alljobs" go.mod
testplan "an empty change list" "$alljobs" ""
[ "$( (scripts/gate-plan.sh --rest; go list ./internal/chunkstore ./cmd/rock-solid ./internal/lsm ./internal/fsclient) | sort)" = "$(go list ./... | sort)" ] ||
	{ echo "gate-branch-test: --rest and the named test jobs are not go list's packages once" >&2; exit 1; }
# --seed-times: from the run's seeds jobs that have ended, a test's seconds over its own count from its hosted parts,
# fresh seeds' too, rounded up: 607 s over 3,333 + 111,111 seeds is 53.04 s for 10,000; a Mac part ignored; other rows
# kept, SEED_TIMES's.
jq -n '{jobs: [{id: 11, name: "seeds (1)"}, {id: 12, name: "seeds (2 rs-mac)"}, {id: 13, name: "seeds (3)"},
	{id: 14, name: "seeds (4)", status: "in_progress"}, {id: 15, name: "lint"}] | map({status: "completed"} + .)}' >"$XDG_CACHE_HOME/jobs-1.json"
printf 'T ok internal/core TestPoolIsFirstFit: part 0/2 of 10000 seeds in 10 s\n' >"$XDG_CACHE_HOME/log-11"
printf 'T ok internal/core TestPoolIsFirstFit: part 1/2 of 10000 seeds in 5 s\n' >"$XDG_CACHE_HOME/log-12"
printf 'T ok internal/lease TestNoLeaseOutlastsItsGrant: part %s in %s s\n' "0/3 of 10000 seeds from 42949672970000" 7 \
	"1/3 of 333333 fresh seeds from 21474836480000" 600 >"$XDG_CACHE_HOME/log-13"
printf 'T ok internal/core TestPoolIsFirstFit: part 1/2 of 10000 seeds in 500 s\n' >"$XDG_CACHE_HOME/log-14"
printf 'T ok internal/core TestPoolIsFirstFit: part 1/2 of 10000 seeds in 500 s\n' >"$XDG_CACHE_HOME/log-15"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r scripts/gate-plan.sh --seed-times 1)
[ "$(grep -c . <<<"$got")" = "$(grep -c . scripts/seed-times.tsv)" ] && grep -qx $'internal/core\tTestPoolIsFirstFit\t20' <<<"$got" &&
	grep -qx $'internal/lease\tTestNoLeaseOutlastsItsGrant\t54' <<<"$got" &&
	[ "$(grep -v -e TestPoolIsFirstFit -e TestNoLeaseOutlasts <<<"$got")" = "$(grep -v -e TestPoolIsFirstFit -e TestNoLeaseOutlasts scripts/seed-times.tsv)" ] ||
	{ echo "gate-branch-test: --seed-times: not 20 s for TestPoolIsFirstFit, 54 s for TestNoLeaseOutlastsItsGrant and every other row kept" >&2; exit 1; }
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r SEED_TIMES=/dev/null scripts/gate-plan.sh --seed-times 1)
[ "$got" = $'internal/core\tTestPoolIsFirstFit\t20\ninternal/lease\tTestNoLeaseOutlastsItsGrant\t54' ] ||
	{ echo "gate-branch-test: --seed-times over an empty SEED_TIMES: not the run's two measures alone: $got" >&2; exit 1; }
# --measured: the newest seed-times artifact of a run pushed to a gate/ branch of this repository, not a fork's, main's
# or an expired one; nothing with none.
jq -n '[{id: 4, expired: true, workflow_run: {id: 40, head_branch: "gate/b"}}, {id: 5, workflow_run: {id: 50, head_branch: "gate/a"}},
	{id: 6, workflow_run: {id: 60, head_branch: "main"}}, {id: 7, workflow_run: {id: 70, head_branch: "gate/c", head_repository_id: 2}}]
	| {artifacts: map({expired: false} + . | .workflow_run += {repository_id: 1} | .workflow_run.head_repository_id //= 1)}' >"$XDG_CACHE_HOME/artifacts.json"
printf 'internal/core\tTestPoolIsFirstFit\t%s\n' 7 >"$XDG_CACHE_HOME/artifact-50"
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r scripts/gate-plan.sh --measured)" = $'internal/core\tTestPoolIsFirstFit\t7' ] &&
	echo '{"artifacts": []}' >"$XDG_CACHE_HOME/artifacts.json" && [ -z "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r scripts/gate-plan.sh --measured)" ] ||
	{ echo "gate-branch-test: --measured: not gate/a's artifact, or not nothing with none" >&2; exit 1; }
# --seed-report: the rows the plan read, SEED_TIMES's over the table's; each kind's seconds on every runner; times the row
# its off-Mac parts took, scaled to all its parts and, for fresh seeds, to their count: 1800 s of 333333 seeds against
# 10 s of 10000 is 5.4, a FLAG; "-" for a kind none of whose parts printed.
printf 'internal/core\tTestPoolIsFirstFit\t20\ninternal/lease\tTestNoLeaseOutlastsItsGrant\t10\n' >"$XDG_CACHE_HOME/measured.tsv"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r SEED_TIMES="$XDG_CACHE_HOME/measured.tsv" scripts/gate-plan.sh --seed-report 1 | tail -n +3)
[ "$got" = $'| internal/lease TestNoLeaseOutlastsItsGrant | 10 | 7 | 600 | 5.4 | FLAG |\n| internal/core TestPoolIsFirstFit | 20 | 15 | - | 1.0 |  |' ] ||
	{ echo "gate-branch-test: --seed-report: $got" >&2; exit 1; }
# A SEED_TIMES row that is not a whole number of seconds is left out, the table's read instead.
printf 'internal/core\tTestPoolIsFirstFit\t1.5\ninternal/lease\tTestNoLeaseOutlastsItsGrant\tabc\n' >"$XDG_CACHE_HOME/measured.tsv"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r SEED_TIMES="$XDG_CACHE_HOME/measured.tsv" scripts/gate-plan.sh --seed-report 1 | awk -F' *[|] *' 'NR > 2 { print $2, $3 }' | sort)
[ "$got" = "$(awk -F'\t' '$2 == "TestPoolIsFirstFit" || $2 == "TestNoLeaseOutlastsItsGrant" { print $1 " " $2, $3 }' scripts/seed-times.tsv | sort)" ] ||
	{ echo "gate-branch-test: --seed-report over rows not whole numbers: $got" >&2; exit 1; }
# The plan's slowest runner past CAP_SECS, and later by more than a part than with the floor, each test's own count,
# cuts the fresh budget, here to the floor, and says so: 6,000,000 s of fresh seeds end it hours later.
echo internal/lease/lease.go >"$XDG_CACHE_HOME/changed"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r CAP_SECS=1 FRESH_SECS=6000000 \
	GITHUB_STEP_SUMMARY="$XDG_CACHE_HOME/summary" CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds | jq -r '.[].units' | awk 'NF == 5 { print $2, $5 }' | sort -u)
want=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk '$1 == "internal/lease" { print $2, $3 }' | sort)
[ "$got" = "$want" ] && grep -q "run 0 s of fresh seeds per test .*; cut from 6000000 s, with which the plan ends at [0-9]* s on the runners online, past 1 s, to end at [0-9]* s" "$XDG_CACHE_HOME/summary" ||
	{ echo "gate-branch-test: --seeds past CAP_SECS: fresh counts \"$got\", want \"$want\", or no cut in the summary" >&2; exit 1; }
# Each reached test runs the regression range main last passed for it (LEDGER, tools/sweep regress): the lane's, but a
# test that failed there its last passing one; range 0, no fourth word, with no ledger.
printf '2026-12-13T00:00:00Z\taaa\t%s\t100\t6\t1.0\t%s\t%s\n' 4294967300 ok - 4294967301 fail TestNoLeaseOutlastsItsGrant@5 >"$XDG_CACHE_HOME/ledger.tsv"
echo go.mod >"$XDG_CACHE_HOME/changed"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r CHANGED_FILE="$XDG_CACHE_HOME/changed" \
	LEDGER="$XDG_CACHE_HOME/ledger.tsv" scripts/gate-plan.sh --seeds | jq -r '.[].units' | awk 'NF < 5 { print $2, $4 }' | sort -u)
want=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $2, ($2 == "TestNoLeaseOutlastsItsGrant" ? 4294967300 : 4294967301) }' | sort -u)
[ "$got" = "$want" ] || { echo "gate-branch-test: --seeds with a ledger: ranges $(diff <(echo "$got") <(echo "$want") | head -3)" >&2; exit 1; }
# conform.yml's gate matrix: the scripted traces once, sweep parts holding seeds 0 to 39 once each, and
# the plants parts resend, slow, rest1 and rest2, where each primary-change plant is in exactly one part.
matrix=$(grep -o "inputs.scripted && '\[[^']*'" .github/workflows/conform.yml | sed "s/^[^']*'//; s/'$//")
[ "$(jq '[.[] | select(.mode == "sweep" and .part == "scripted")] | length' <<<"$matrix")" = 1 ] &&
	[ "$(jq '[.[] | select(.mode == "sweep" and .part != "scripted") | .part | split("-") | map(tonumber) | range(.[0]; .[1] + 1)] | sort == [range(40)]' <<<"$matrix")" = true ] &&
	[ "$(jq -r '[.[] | select(.mode == "plants") | .part] | sort | join(" ")' <<<"$matrix")" = "resend rest1 rest2 slow" ] ||
	{ echo "gate-branch-test: conform.yml's gate matrix: not the scripted traces, seeds 0 to 39 once and the plants' four parts: $matrix" >&2; exit 1; }
eval "$(sed -n -e '/^rplants=/p' -e '/^pslow=/p' -e '/^baseline() /p' -e '/^mine() {/,/^}/p' scripts/conform.sh)"
for plant in $(sed -n 's/^	{"\([a-zA-Z]*\)", func(r \*primaryRun).*/\1/p' internal/chunkstore/conform_test.go); do
	parts=
	for part in resend slow rest1 rest2; do ! mine "$plant" || parts+=" $part"; done
	[ "$(wc -w <<<"$parts")" -eq 1 ] || { echo "gate-branch-test: conform.sh plants: $plant is in parts:$parts" >&2; exit 1; }
done
# Mac seeds jobs of a million seconds outlast the plan whatever scripts/model-times.tsv says.
plan "the Mac running seeds jobs" "hosted sys2" SEEDS="$(jq -c 'map(if .runner == "rs-mac" then .secs = 1e6 else . end)' <<<"$seeds")"
[ "$(jq '[.[] | select(.runner == "rs-mac")] | length' <<<"$jobs")" -lt "$(jq '[.[] | select(.runner == "rs-mac")] | length' <<<"$idle")" ] ||
	{ echo "gate-branch-test: plan, the Mac running seeds jobs: as many model jobs on rs-mac as with the Mac idle" >&2; exit 1; }
# The heartbeat's ":F", the Mac ledger's cpu free of other work, counts one runner per 4 cpu, a runner's job's booking.
seedsplan "the Mac's ledger with 5 cpu free" "hosted rs-mac sys2" MAC_RUNNERS=2@1000000:5
[ "$(jq '[.[] | select(.runner == "rs-mac") | .units | split("\n")[]] | length' <<<"$seeds")" -lt "$idlemac" ] ||
	{ echo "gate-branch-test: --seeds, the Mac's ledger with 5 cpu free: as many parts on rs-mac as with it idle" >&2; exit 1; }
seedsplan "the Mac's ledger with 3 cpu free" "hosted sys2" MAC_RUNNERS=2@1000000:3
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" MAC_RUNNERS=2@1000000:5 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r scripts/gate-plan.sh --self-hosted)" = "rs-mac 1 sys2 1" ] ||
	{ echo "gate-branch-test: --self-hosted with the Mac's ledger 5 cpu free: not \"rs-mac 1 sys2 1\"" >&2; exit 1; }
# mac-runners.sh's heartbeat: the fleet ends its Mac chunk once any request waits in the Mac's ledger (tools/fleet's
# yield), so a runner's job gets the fleet's cores within a minute and they count free; another session's do not.
hb=$XDG_CACHE_HOME/hb
mkdir -p "$hb/home/.claude/bin" "$hb/bin"
printf '%s\n' '#!/bin/sh' 'cat <<L' 'capacity 12 cpu 52 GB; running 12 cpu 18 GB; free 0 cpu 34 GB' \
	'  running     4 cpu     6 GB    27m  pid 29815  the-farm: m4-shelf gate' \
	'  running     8 cpu    12 GB     0m  pid 39848  rock-solid fleet: range 1073741832 part 2/8' 'L' >"$hb/home/.claude/bin/res"
printf '#!/bin/sh\nexit 0\n' >"$hb/bin/limactl"
printf '#!/bin/sh\nfor a; do :; done; echo "$a" >"$HB_OUT"; kill -KILL $PPID\n' >"$hb/bin/gh"
# hbrunners BAD ONLINE: poll.py's file with so many online rs-mac runners that are not rs-ci ones, and so many that are.
hbrunners() {
	mkdir -p "$hb/state/runs"
	jq -n --argjson bad "$1" --argjson on "$2" '{at: now, runs: [], jobs: {}, runners: [(range($bad) | [{name: "rs-mac"}]), (range($on) | [{name: "rs-mac"}, {name: "rs-ci"}])
		| {status: "online", labels: .}]}' >"$hb/state/runs/github.json"
}
hbrunners 0 2
printf '#!/bin/sh\nkill -KILL $PPID\n' >"$hb/bin/sleep"
chmod +x "$hb/home/.claude/bin/res" "$hb"/bin/*
env HOME="$hb/home" RS_DEV_STATE="$hb/state" HB_OUT="$hb/out" PATH="$hb/bin:$PATH" scripts/mac-runners.sh heartbeat || true
[ "$(sed 's/.*://' "$hb/out")" = 8 ] ||
	{ echo "gate-branch-test: mac-runners.sh heartbeat, the fleet holding 8 of 12 cpu and an agent 4: \"$(cat "$hb/out")\", want 8 free" >&2; exit 1; }
# beat offers the runners only while every online rs-mac runner is an rs-ci one; with GB both, only while the
# ledger has GB free (rs-ci.sh offering a stopped VM); without, those GitHub has online (the VM up).
for c in "1 2 0 no" "0 0 35 no" "0 0 34 2" "0 1 - 1" "0 0 - no"; do
	read -r bad online gb want <<<"$c"
	[ "$gb" != - ] || gb=
	rm -f "$hb/out"
	hbrunners "$bad" "$online"
	env HOME="$hb/home" RS_DEV_STATE="$hb/state" HB_OUT="$hb/out" PATH="$hb/bin:$PATH" scripts/mac-runners.sh beat $gb 2>/dev/null || true
	[ "$(sed 's/@.*//' "$hb/out" 2>/dev/null || echo no)" = "$want" ] ||
		{ echo "gate-branch-test: mac-runners.sh beat with $bad non-rs-ci and $online rs-ci runners online and ${gb:-no} GB wanted of 34 free: offered \"$(cat "$hb/out" 2>/dev/null)\", want $want" >&2; exit 1; }
done
# While a boxrun has one runner's memory, one runner fewer is offered.
hbrunners 0 2; rm -f "$hb/out"
cp "$hb/home/.claude/bin/res" "$hb/home/.claude/bin/res.bak"
awk '/^L$/ && !d { print "  running     2 cpu     0 GB     1m  pid 5  rock-solid boxrun in rs-ci (lent): x"; d = 1 } { print }' "$hb/home/.claude/bin/res.bak" >"$hb/home/.claude/bin/res"
env HOME="$hb/home" RS_DEV_STATE="$hb/state" HB_OUT="$hb/out" PATH="$hb/bin:$PATH" scripts/mac-runners.sh beat 2>/dev/null || true
[ "$(sed 's/@.*//' "$hb/out" 2>/dev/null)" = 1 ] || { echo "gate-branch-test: mac-runners.sh beat beside a lent boxrun: \"$(cat "$hb/out" 2>/dev/null)\", want 1 runner" >&2; exit 1; }

# Other runs: a sweep, 3, which the gate has just cancelled; gate run 4, on a commit before the TLC
# runner, so it shares no cache key; a try run, 5; gate runs 7, on this tree with one spec changed, and 8,
# on this tree. This run is 6, or 9 after the gates.
jq -n '[range(500) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-3.json"
echo '{"jobs": []}' | tee "$XDG_CACHE_HOME/jobs-4.json" "$XDG_CACHE_HOME/jobs-7.json" >"$XDG_CACHE_HOME/jobs-8.json"
# Run 7's commit, unreferenced, is HEAD with a line added to one spec, so it shares every other key.
old=$(export GIT_INDEX_FILE=$XDG_CACHE_HOME/index GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@t GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@t && git read-tree HEAD && spec=models/epoch/epoch.tla &&
	git update-index --cacheinfo "100644,$({ git show "HEAD:$spec" && echo '\* changed'; } | git hash-object -w --stdin),$spec" &&
	git commit-tree "$(git write-tree)" -p HEAD -m "gate-branch-test: a spec changed")
jq -n --arg pin "$(git rev-parse "$(git log -1 --format=%H -G'^(version|sha256)=' -- scripts/models.sh)^")" \
	--arg old "$old" --arg new "$(git rev-parse HEAD)" '[
	{databaseId: 3, workflowName: "sweep", event: "schedule", headSha: "0"}, {databaseId: 4, workflowName: "gate", event: "push", headSha: $pin},
	{databaseId: 5, workflowName: "try", event: "workflow_dispatch", headSha: "0"},
	{databaseId: 7, workflowName: "gate", event: "push", headSha: $old}, {databaseId: 8, workflowName: "gate", event: "push", headSha: $new}]' \
	>"$XDG_CACHE_HOME/runs-in_progress.json"
jq '[.[] | select(.workflowName == "gate")]' "$XDG_CACHE_HOME/runs-in_progress.json" >"$XDG_CACHE_HOME/gate-runs-in_progress.json"
# 20 hosted jobs, 4 on the two Macs and 1 on sys2 put every runner 300 s back, which changes nothing.
jq -n '[range(20) | {status: "queued", labels: ["ubuntu-latest"]}] + [range(4) | {status: "queued", labels: ["self-hosted", "rs-mac"]}]
	+ [{status: "in_progress", labels: ["self-hosted", "sys2"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
plan "every runner 300 s back, run 6" "hosted rs-mac sys2" GITHUB_RUN_ID=6
[ "$jobs" = "$idle" ] || { echo "gate-branch-test: plan, every runner 300 s back: not the plan of an idle GitHub" >&2; exit 1; }
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r scripts/gate-plan.sh --self-hosted)" = "rs-mac 0 sys2 0" ] ||
	{ echo "gate-branch-test: --self-hosted with 4 rs-mac and 1 sys2 jobs busy: not \"rs-mac 0 sys2 0\"" >&2; exit 1; }
# A hosted job running elsewhere, as a try job, holds its runner, where a queued one delays every runner 300 s / 20:
# 6 running give the self-hosted runners more than 6 queued.
jq -n '[range(6) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
fplan "6 hosted jobs queued elsewhere, run 6" GITHUB_RUN_ID=6
queued6=$jobs
jq -n '[range(6) | {status: "in_progress", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
fplan "6 hosted jobs running elsewhere, run 6" GITHUB_RUN_ID=6
[ "$(selfsecs "$jobs")" -gt "$(selfsecs "$queued6")" ] ||
	{ echo "gate-branch-test: plan, 6 hosted jobs running elsewhere: no more self-hosted work than 6 queued" >&2; exit 1; }
# 12-07: 93 hosted jobs queued or running elsewhere give the self-hosted runners more.
jq -n '[range(93) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r scripts/gate-plan.sh --self-hosted)" = "rs-mac 2 sys2 1" ] ||
	{ echo "gate-branch-test: --self-hosted with no self-hosted job busy: not \"rs-mac 2 sys2 1\"" >&2; exit 1; }
plan "a crowded GitHub, run 6" "hosted rs-mac sys2" GITHUB_RUN_ID=6
[ "$(jq '[.[] | select(.runner != "hosted")] | length' <<<"$jobs")" -gt "$(jq '[.[] | select(.runner != "hosted")] | length' <<<"$idle")" ] ||
	{ echo "gate-branch-test: plan, a crowded GitHub: no more self-hosted jobs than with GitHub idle" >&2; exit 1; }
# 12-08: the Macs ended their parts in 12 to 30 minutes and idled while 7 or 8 hosted seeds jobs queued for hours.
seedsplan "a crowded GitHub" "hosted rs-mac sys2" GITHUB_RUN_ID=6
[ "$(jq '[.[] | select(.runner == "rs-mac") | .units | split("\n")[]] | length' <<<"$seeds")" -gt "$idlemac" ] &&
	[ "$(jq '[.[] | select(.runner == "hosted")] | length' <<<"$seeds")" -lt "$(jq '[.[] | select(.runner == "hosted")] | length' <<<"$idleseeds")" ] ||
	{ echo "gate-branch-test: --seeds, a crowded GitHub: no more parts on rs-mac, or no fewer hosted jobs, than with GitHub idle" >&2; exit 1; }
# While GitHub is backed up each Mac runner takes jobs of at most 900 s one after another, rather than one and
# then idle while the gate's hosted seeds jobs queue, and sys2 takes some too (the runners above).
[ "$(jq '[.[] | select(.runner == "rs-mac")] | length' <<<"$seeds")" -gt 2 ] ||
	{ echo "gate-branch-test: --seeds, a crowded GitHub: no more rs-mac jobs than its 2 runners" >&2; exit 1; }
# A Mac seeds job has 60 minutes, its wait in the Mac's ledger included (12-08: up to 11.5 minutes), and 12-08's took
# up to 2.25 times their plan: however crowded GitHub is, no Mac job is planned past the 900 s its runner books there.
cp "$XDG_CACHE_HOME/jobs-5.json" "$XDG_CACHE_HOME/saved-jobs"
jq -n '[range(140) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
for m in 1 2; do
	seedsplan "140 hosted jobs elsewhere, $m Mac runners" "hosted rs-mac sys2" GITHUB_RUN_ID=6 MAC_RUNNERS=$m@1000000
	longest=$(jq '[.[] | select(.runner == "rs-mac") | .secs] | max' <<<"$seeds")
	[ "$longest" -le 900 ] ||
		{ echo "gate-branch-test: --seeds, 140 hosted jobs elsewhere, $m Mac runners: a Mac job planned for $longest s" >&2; exit 1; }
done
# 180 hosted jobs queued elsewhere put the hosted runners 2,700 s back, past CAP_SECS, whatever the fresh seeds: a
# lease change's fresh seeds, which the Macs and sys2 end long before, keep their budget, as cutting them ends the
# plan no sooner (gatespeed-review: the cut fell to the floor for an end of 3,501 s against 3,450).
jq -n '[range(180) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
echo internal/lease/lease.go >"$XDG_CACHE_HOME/changed"
: >"$XDG_CACHE_HOME/summary"
env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2@1000000 SYS2_UP=yes SYS2_LOAD=0 NOW=1200 GH_REPO=o/r GITHUB_RUN_ID=6 \
	GITHUB_STEP_SUMMARY="$XDG_CACHE_HOME/summary" CHANGED_FILE="$XDG_CACHE_HOME/changed" scripts/gate-plan.sh --seeds >/dev/null
grep -q "which run 600 s of fresh seeds per test" "$XDG_CACHE_HOME/summary" ||
	{ echo "gate-branch-test: --seeds, hosted 2,700 s back: fresh seeds cut though the cut ends the plan no sooner: $(grep -o 'which run.*' "$XDG_CACHE_HOME/summary")" >&2; exit 1; }
# 12-08: in a burst of gates the first took both Macs and every later one planned none, though the Macs' backlog
# was 15 minutes and hosted's 100: another run's job on a self-hosted runner delays it, it doesn't remove it.
jq -n '[range(93) | {status: "queued", labels: ["ubuntu-latest"]}] + [range(4) | {status: "queued", labels: ["self-hosted", "rs-mac"]}]
	+ [{status: "in_progress", labels: ["self-hosted", "sys2"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
seedsplan "a crowded GitHub, the Macs and sys2 with jobs of another gate" "hosted rs-mac sys2" GITHUB_RUN_ID=6
# 10 hosted jobs running and none queued leave 10 runners free: the plan of an idle GitHub.
jq -n '[range(10) | {status: "in_progress", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
seedsplan "10 hosted jobs running elsewhere" "hosted rs-mac sys2" GITHUB_RUN_ID=6
[ "$seeds" = "$idleseeds" ] || { echo "gate-branch-test: --seeds, 10 hosted jobs running and runners free: not the plan of an idle GitHub" >&2; exit 1; }
cp "$XDG_CACHE_HOME/saved-jobs" "$XDG_CACHE_HOME/jobs-5.json"
# A nightly models run's hosted jobs past its max-parallel wait on it, not for a runner: only its 5 running count,
# here beside 20 hosted jobs elsewhere.
cp "$XDG_CACHE_HOME/runs-in_progress.json" "$XDG_CACHE_HOME/saved-runs"
cp "$XDG_CACHE_HOME/jobs-5.json" "$XDG_CACHE_HOME/saved-jobs"
jq -n '[range(20) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
jq '. + [{databaseId: 10, workflowName: "models", event: "schedule", headSha: "0"}]' "$XDG_CACHE_HOME/saved-runs" >"$XDG_CACHE_HOME/runs-in_progress.json"
for q in 0 38; do
	jq -n --argjson q $q '[range(5) | {status: "in_progress", labels: ["ubuntu-latest"]}] + [range($q) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-10.json"
	seedsplan "a nightly with $q jobs queued" "hosted rs-mac sys2" GITHUB_RUN_ID=6
	eval "nightly$q=\$seeds"
done
[ "$nightly0" = "$nightly38" ] || { echo "gate-branch-test: --seeds: a nightly's queued models jobs counted as holding runners" >&2; exit 1; }
cp "$XDG_CACHE_HOME/saved-runs" "$XDG_CACHE_HOME/runs-in_progress.json"
cp "$XDG_CACHE_HOME/saved-jobs" "$XDG_CACHE_HOME/jobs-5.json"
# --earlier names the earlier gate runs sharing a cache key, and --wait waits while one has its plan or
# a model job left.
earlier() { env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r GITHUB_RUN_ID=$1 scripts/gate-plan.sh --earlier; }
e6=$(earlier 6) e9=$(earlier 9)
[ "$e6" = "" ] && [ "$e9" = "7 8" ] || { echo "gate-branch-test: --earlier: \"$e6\" for run 6, \"$e9\" for run 9" >&2; exit 1; }
# A run whose jobs all wait for runners reads as queued (12-10: a stacked gate's plan missed its base's, 48530590644,
# and checked its 49 epoch configurations again).
jq '[.[] | select(.databaseId == 8)]' "$XDG_CACHE_HOME/gate-runs-in_progress.json" >"$XDG_CACHE_HOME/gate-runs-queued.json"
jq '[.[] | select(.databaseId != 8)]' "$XDG_CACHE_HOME/gate-runs-in_progress.json" >"$XDG_CACHE_HOME/gate-runs-in_progress.json.new"
mv "$XDG_CACHE_HOME/gate-runs-in_progress.json.new" "$XDG_CACHE_HOME/gate-runs-in_progress.json"
[ "$(earlier 9)" = "7 8" ] || { echo "gate-branch-test: --earlier: \"$(earlier 9)\" for run 9 with run 8 queued" >&2; exit 1; }
waits() { env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r WAIT_SECS=0 scripts/gate-plan.sh --wait 7 8 | sort | uniq -c | awk '{ $1 = $1 } 1'; }
jq -n '{jobs: [{name: "plan", status: "completed"}, {name: "models (a)", status: "completed"}]}' >"$XDG_CACHE_HOME/jobs-7.json"
jq -n '{jobs: [{name: "plan", status: "completed"}, {name: "models (b)", status: "in_progress"}]}' >"$XDG_CACHE_HOME/jobs-8.json"
[ "$(waits)" = "20 earlier gate runs still checking: 8" ] || { echo "gate-branch-test: --wait with run 8 checking: $(waits)" >&2; exit 1; }
jq -n '{jobs: [{name: "changes", status: "completed"}, {name: "wait", status: "in_progress"}]}' >"$XDG_CACHE_HOME/jobs-8.json"
[ "$(waits)" = "20 earlier gate runs still checking: 8" ] || { echo "gate-branch-test: --wait with run 8 not planned yet: $(waits)" >&2; exit 1; }
jq -n '{jobs: [{name: "plan", status: "completed"}, {name: "models", status: "completed"}]}' >"$XDG_CACHE_HOME/jobs-8.json"
[ "$(waits)" = "1 earlier gate runs still checking: none" ] || { echo "gate-branch-test: --wait with both done: $(waits)" >&2; exit 1; }
rm "$XDG_CACHE_HOME"/*runs-*.json
jq -r '.[].keys | fromjson[]' <<<"$jobs" >"$XDG_CACHE_HOME/passed"
configs=0 plan "every pass cached, as after the wait for an earlier run on this tree" ""
[ "$jobs" = "[]" ] || { echo "gate-branch-test: plan, every pass cached: $jobs" >&2; exit 1; }
# --passes: the configurations a try run's models.sh ci log says passed, keyed as the plan keys them, 16 a job; a
# pass cached from a try/** branch counts as one from gate/**, one from another branch does not.
passes() { scripts/gate-plan.sh --passes "$XDG_CACHE_HOME/models.log" "$@"; }
want=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=pull_request RECHECK=true scripts/gate-plan.sh | jq -c '[.[] | [(.configs | split(" ")), (.keys | fromjson)] | transpose[]
	| select(.[0] | test("^epoch/")) | {(.[0]): .[1]}] | add')
jq -r 'keys[:17][] | "ok   \(.): depth 3, 10 distinct states, 5s"' <<<"$want" >"$XDG_CACHE_HOME/models.log"
printf 'FAIL epoch/ci-gone.cfg: over its 2000s budget\nok   epoch/near-x.cfg: depth 1\nok   epoch/ci-gone.cfg: depth 1\n' >>"$XDG_CACHE_HOME/models.log"
got=$(passes env CI_LIMIT=2000 scripts/models.sh ci epoch)
[ "$(jq -c '[.[].keys | length]' <<<"$got")" = "[16,1]" ] &&
	[ "$(jq -Sc '[.[] | [.keys, (.lines | map(split(":")[0][5:]))] | transpose[] | {(.[1]): .[0]}] | add' <<<"$got")" = "$(jq -Sc 'to_entries | sort_by(.key)[:17] | from_entries' <<<"$want")" ] ||
	{ echo "gate-branch-test: --passes: not the 17 passed configurations at the plan's keys, 16 a job: $got" >&2; exit 1; }
# models.sh hands CI_LIMIT to perl's alarm, which reads it in decimal and takes 0 as no limit at all.
for cmd in "env CI_LIMIT=2001 scripts/models.sh ci epoch" "env CI_LIMIT=0 scripts/models.sh ci epoch" "env CI_LIMIT=09999 scripts/models.sh ci epoch" "WORKERS=16 scripts/models.sh ci epoch" "env HEAP=8g scripts/models.sh ci epoch" "scripts/models.sh deep epoch" "go test ./internal/sim" "bash -c scripts/models.sh"; do
	[ "$(passes $cmd)" = "[]" ] || { echo "gate-branch-test: --passes for \"$cmd\": not []" >&2; exit 1; }
done
[ "$(CI_LIMIT=5000 passes scripts/models.sh ci)" = "[]" ] && [ "$(WORKERS=8 passes scripts/models.sh ci)" = "[]" ] &&
	[ "$(passes WORKERS=4 HEAP=4g scripts/models.sh | jq length)" = 2 ] ||
	{ echo "gate-branch-test: --passes: CI_LIMIT=5000 or WORKERS=8 from the environment counted, or models.sh's default ci mode not" >&2; exit 1; }
: >"$XDG_CACHE_HOME/empty.log"
[ "$(scripts/gate-plan.sh --passes "$XDG_CACHE_HOME/empty.log" scripts/models.sh ci epoch)" = "[]" ] ||
	{ echo "gate-branch-test: --passes with no pass is not [], so try.yml's passes job starts for nothing" >&2; exit 1; }
first=$(jq -r 'to_entries[0] | .key' <<<"$want") second=$(jq -r 'to_entries[1] | .key' <<<"$want")
jq -n --arg a "$(jq -r --arg c "$first" '.[$c]' <<<"$want")" --arg b "$(jq -r --arg c "$second" '.[$c]' <<<"$want")" \
	'[{key: $a, ref: "refs/heads/try/x"}, {key: $b, ref: "refs/heads/feature"}]' >"$XDG_CACHE_HOME/passed.json"
got=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=pull_request scripts/gate-plan.sh | jq -r '[.[].configs | split(" ")[]]')
[ "$(jq --arg a "$first" --arg b "$second" 'index($a) == null and index($b) != null' <<<"$got")" = true ] ||
	{ echo "gate-branch-test: plan: a try/** pass not skipped, or another branch's skipped" >&2; exit 1; }
rm "$XDG_CACHE_HOME/passed.json"
[ "$(grep -c "^      - { if: \"hashFiles('pass/[0-9]*/result') != ''\", uses: actions/cache/save@[0-9a-f]*, with: { path: pass/[0-9]*, key: \"\${{ matrix.keys\[[0-9]*\] }}\" } }$" .github/workflows/try.yml)" = 16 ] ||
	{ echo "gate-branch-test: try.yml's passes job does not save 16 passes a job" >&2; exit 1; }
# Each input of a configuration's result changes its cache key, and no other file does, on a copy of one model with
# modules planted below the one the configuration names: chain_a, whose instance chain_b extends chain_c.
tree=$XDG_CACHE_HOME/tree
mkdir -p "$tree/scripts" "$tree/models/epoch"
cp models/epoch/*.tla models/epoch/{ci-refills-stay,neg-abort-keeps-term}.cfg "$tree/models/epoch"
cp scripts/gate-plan.sh scripts/models.sh scripts/model-times.tsv "$tree/scripts"
grep -qx '\\\* module: epoch_split' models/epoch/ci-refills-stay.cfg && grep -q '^EXTENDS epoch$' models/epoch/epoch_split.tla ||
	{ echo "gate-branch-test: ci-refills-stay no longer checks a module that extends another: take another configuration" >&2; exit 1; }
sed -i.bak 's/^EXTENDS epoch$/EXTENDS epoch, chain_a/' "$tree/models/epoch/epoch_split.tla" && rm "$tree/models/epoch/epoch_split.tla.bak"
printf -- '---- MODULE chain_a ----\nB == INSTANCE chain_b\n====\n' >"$tree/models/epoch/chain_a.tla"
printf -- '---- MODULE chain_b ----\nEXTENDS Integers,\n\tchain_c\n====\n' >"$tree/models/epoch/chain_b.tla"
printf -- '---- MODULE chain_c ----\nC == 1\n====\n' >"$tree/models/epoch/chain_c.tla"
printf 'ok   epoch/%s.cfg: depth 1\n' ci-refills-stay neg-abort-keeps-term >"$XDG_CACHE_HOME/models.log"
treekeys() { "$tree/scripts/gate-plan.sh" --passes "$XDG_CACHE_HOME/models.log" scripts/models.sh ci epoch | jq -r '.[].keys[]' | grep -- "-$1.cfg-"; }
# rekeys WANT CONFIG FILE: whether a change of FILE gives CONFIG a new key: yes or no.
rekeys() {
	local was now
	was=$(treekeys "$2")
	cp "$tree/$3" "$XDG_CACHE_HOME/saved"
	echo '\* changed' >>"$tree/$3"
	now=$(treekeys "$2")
	cp "$XDG_CACHE_HOME/saved" "$tree/$3"
	[ -n "$was" ] && [ -n "$now" ] && [ "$1" = "$([ "$was" = "$now" ] && echo no || echo yes)" ] ||
		{ echo "gate-branch-test: a change of $3 gives $2.cfg a new cache key: want $1 ($was, then $now)" >&2; exit 1; }
}
for f in models/epoch/{ci-refills-stay.cfg,epoch_split.tla,epoch.tla,chain_a.tla,chain_b.tla,chain_c.tla} scripts/models.sh; do
	rekeys yes ci-refills-stay "$f"
done
rekeys no ci-refills-stay models/epoch/trace_epoch.tla
rekeys yes neg-abort-keeps-term models/epoch/epoch.tla
rekeys no neg-abort-keeps-term models/epoch/epoch_split.tla
# A configuration whose modules deps cannot tell is keyed on every module of its model.
sed -i.bak 's/^\(\\\* module:\).*/\1 gone/' "$tree/models/epoch/ci-refills-stay.cfg" && rm "$tree/models/epoch/ci-refills-stay.cfg.bak"
rekeys yes ci-refills-stay models/epoch/trace_epoch.tla
cp models/epoch/ci-refills-stay.cfg "$tree/models/epoch"
sed -i.bak 's/^if \[ "${1:-}" = deps \]; then$/&\n\texit 1/' "$tree/scripts/models.sh" && rm "$tree/scripts/models.sh.bak"
! "$tree/scripts/models.sh" deps epoch/neg-abort-keeps-term.cfg || { echo "gate-branch-test: the planted models.sh deps does not fail" >&2; exit 1; }
rekeys yes neg-abort-keeps-term models/epoch/trace_epoch.tla
cp scripts/models.sh "$tree/scripts"
# A pass under a whole-model key still counts after a change of a module its check does not read, and not after one it does.
git -C "$tree" init -q && git -C "$tree" add . && git -C "$tree" -c user.name=t -c user.email=t@t commit -qm t
for c in ci-refills-stay neg-abort-keeps-term; do
	echo "models-ci-epoch-$c.cfg-$(LC_ALL=C; cat "$tree"/models/epoch/*.tla "$tree/models/epoch/$c.cfg" "$tree/scripts/models.sh" | sha256sum | cut -d' ' -f1)"
done >"$XDG_CACHE_HOME/passed"
treeplan() { env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=pull_request TESTS='[]' WHOLE_KEYS="$(git -C "$tree" rev-parse HEAD)" "$tree/scripts/gate-plan.sh" | jq -r '[.[].configs | split(" ")[]] | sort | join(" ")'; }
echo '\* changed' >>"$tree/models/epoch/trace_epoch.tla"
got=$(treeplan)
[ -z "$got" ] || { echo "gate-branch-test: passes under whole-model keys, a module no check reads changed: $got planned again" >&2; exit 1; }
echo '\* changed' >>"$tree/models/epoch/epoch_split.tla"
got=$(treeplan)
[ "$got" = epoch/ci-refills-stay.cfg ] || { echo "gate-branch-test: passes under whole-model keys, epoch_split.tla changed: planned \"$got\", want epoch/ci-refills-stay.cfg" >&2; exit 1; }
# A job some job it needs, in turn, may skip is itself skipped unless its if: holds a status function,
# however its own needs ended, as lint and the model jobs were whenever the wait job was.
bad=$(awk '/^  [a-z-]+:$/ { j = substr($1, 1, length($1) - 1) }
	/^    needs:/ { sub(/^    needs: */, ""); gsub(/[][ ]/, ""); needs[j] = $0 }
	/^    if:/ { cond[j] = $0 }
	function skips(j,   n, i, a) { if (j in cond) return 1; n = split(needs[j], a, ","); for (i = 1; i <= n; i++) if (skips(a[i])) return 1; return 0 }
	END { for (j in needs) { n = split(needs[j], a, ","); for (i = 1; i <= n; i++) if (skips(a[i]) && cond[j] !~ /always\(\)|cancelled\(\)|failure\(\)/) print j } }' .github/workflows/gate.yml)
[ -z "$bad" ] || { echo "gate-branch-test: gate.yml jobs skipped whenever a job they need in turn is: $bad" >&2; exit 1; }
# A failed gate stops: each check job's last step, on its failure or cancel (a timeout cancels a job), cancels the
# run, so its other jobs free their runners at once, and the job's token may cancel.
cancellers() {
	awk '/^  [a-z-]+:$/ { j = substr($1, 1, length($1) - 1) } /^      - / { s[j] = "" } /^      actions: write$/ { w[j] = 1 }
		j != "" { s[j] = s[j] $0 "\t" }
		END { for (j in s) if (w[j] && s[j] ~ /^      - if: \(?failure\(\) \|\| cancelled\(\)[^\t]*\t *run: gh run cancel "\$GITHUB_RUN_ID"\t/) print j }' "$1" | sort | paste -s -d ' ' -
}
got="$(cancellers .github/workflows/gate.yml); $(cancellers .github/workflows/conform.yml)"
[ "$got" = "lint models seeds test; traces" ] ||
	{ echo "gate-branch-test: jobs whose failure cancels the gate: \"$got\", want \"lint models seeds test; traces\"" >&2; exit 1; }
# conform.yml's jobs run in their caller's run on the caller's token, which a called job can narrow but never widen:
# a caller that grants less than a job asks for fails to start ("The nested job ... is requesting 'actions: write',
# but is only allowed 'actions: none'"), as conform-explore would every Tuesday and Friday.
for f in $(grep -l 'uses: ./.github/workflows/conform.yml' .github/workflows/*.yml); do
	! grep -q '^ *actions: write$' .github/workflows/conform.yml || grep -q '^ *actions: write$' "$f" ||
		{ echo "gate-branch-test: $f calls conform.yml, whose job asks for actions: write, without granting it" >&2; exit 1; }
done
# The cancel keeps the passes the model jobs found: the step that writes them and all 16 saves run always().
got=$(awk '/^  [a-z-]+:$/ { m = $1 == "models:" } m && /cancelled\(\) && hashFiles/ { c++ } m && /always\(\) && hashFiles\(.pass\// { a++ }
	m && /^      - if: always\(\)$/ { p++ } END { print c + 0, a + 0, p + 0 }' .github/workflows/gate.yml)
[ "$got" = "0 16 1" ] || { echo "gate-branch-test: models' passes not saved on a cancel (cancelled-only saves, always() saves, always() pass step): $got" >&2; exit 1; }
echo "gate-branch-test: ok"
