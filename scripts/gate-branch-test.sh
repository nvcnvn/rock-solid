#!/bin/bash
# Checks what scripts/gate-branch.sh --plan picks for known commits of main's history.
set -euo pipefail
cd "$(dirname "$0")/.."
XDG_CACHE_HOME=$(mktemp -d)
export XDG_CACHE_HOME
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

expect 60bb08f "a docs-only commit" "lint" "MODEL_GATE_BASE=$(git rev-parse 60bb08f^) "
expect 1c029ed "a voters-only model commit" "models-voters lint"
expect d5792d8 "a test of internal/meta" "go-test seeds linux-test lint" "go-test: .*/internal/meta( |$)" "seeds: .*TestTxnsMatchTheOracle" \
	"linux-test: .* go test -p 1 -parallel 4 -count=1 -timeout 30m [^ ]*/cmd/rock-solid [^ ]*/internal/driver/tcp$"
expect 579776c "the voter model with internal/meta" "models-sessions models-voters go-test seeds linux-test lint" "go-test: .*/internal/meta( |$)"
expect bc531d7 "a Linux-only test of internal/driver/uring" "go-test seeds linux-test lint" \
	"linux-test: .*--security-opt seccomp=unconfined .*golang:$(git show bc531d7:go.mod | sed -n "s/^toolchain go//p") go test -p 1 -parallel 4 -count=1 -timeout 30m [^ ]*/internal/driver/uring$"
RS_GATE_NO_LINUX=1 expect bc531d7 "the same with RS_GATE_NO_LINUX=1" "go-test seeds lint" "^skip linux-test: by operator"

# The gate's model plan (scripts/gate-plan.sh) on this tree, with gh, systemctl and date stubbed:
# gh lists the cached passes in $XDG_CACHE_HOME/passed, the runs in runs-<status>.json (gate runs in
# gate-runs-<status>.json) and a run's
# jobs in jobs-<id>.json, through the plan's own filters; systemctl answers SYS2_UP, date says NOW.
mkdir -p "$XDG_CACHE_HOME/bin"
cat >"$XDG_CACHE_HOME/bin/gh" <<'EOF'
#!/bin/bash
[ "$1" != cache ] || exec cat "$XDG_CACHE_HOME/passed"
f= g= q=.
while [ $# -gt 0 ]; do
	case $1 in
	--workflow) [ "$2" = gate.yml ] || exit 0; g=gate- ;;
	--status) f=$XDG_CACHE_HOME/${g}runs-$2.json ;;
	repos/*) f=$XDG_CACHE_HOME/jobs-$(cut -d/ -f6 <<<"$1").json ;;
	-q) q=$2 ;;
	esac
	shift
done
[ ! -f "$f" ] || jq -r "$q" "$f"
EOF
printf '#!/bin/sh\n[ "$SYS2_UP" = yes ]\n' >"$XDG_CACHE_HOME/bin/systemctl"
printf '#!/bin/sh\necho "$NOW"\n' >"$XDG_CACHE_HOME/bin/date"
chmod +x "$XDG_CACHE_HOME"/bin/*
: >"$XDG_CACHE_HOME/passed"
configs=$(cd models && ls -- */ci*.cfg */neg-*.cfg | grep -c .)
# plan WHAT RUNNERS [VAR=VALUE...]: the plan holds every configuration once, on exactly RUNNERS.
plan() {
	local what=$1 want=$2 got
	shift 2
	jobs=$(env PATH="$XDG_CACHE_HOME/bin:$PATH" EVENT=push MAC_RUNNERS=2 SYS2_UP=yes NOW=1200 GH_REPO=o/r "$@" scripts/gate-plan.sh)
	got=$(jq -r '[.[].runner] | unique | join(" ")' <<<"$jobs")
	[ "$got" = "$want" ] || { echo "gate-branch-test: plan, $what: runners \"$got\", want \"$want\"" >&2; exit 1; }
	[ "$(jq '[.[].configs | split(" ")[]] | length' <<<"$jobs")" = "$configs" ] || { echo "gate-branch-test: plan, $what: not every configuration once" >&2; exit 1; }
}
plan "a pull request" "hosted" EVENT=pull_request
plan "the Mac down" "hosted sys2" MAC_RUNNERS=
plan "sys2's service down" "hosted rs-mac" SYS2_UP=no
plan "the hour before the nightly conform" "hosted rs-mac" NOW=0300
plan "Mac and sys2 up" "hosted rs-mac sys2"
idle=$jobs

# Other runs: a sweep, 3, which the gate has just cancelled; gate run 4, on a commit before the TLC
# runner, so it shares no cache key; a try run, 5; gate runs 7, on the commit before the last spec change, and 8,
# on this tree. This run is 6, or 9 after the gates.
jq -n '[range(500) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-3.json"
echo '{"jobs": []}' | tee "$XDG_CACHE_HOME/jobs-4.json" "$XDG_CACHE_HOME/jobs-7.json" >"$XDG_CACHE_HOME/jobs-8.json"
jq -n --arg pin "$(git rev-parse "$(git log -1 --format=%H -G'^(version|sha256)=' -- scripts/models.sh)^")" \
	--arg old "$(git rev-parse "$(git log -1 --format=%H -- 'models/*/*.tla')^")" --arg new "$(git rev-parse HEAD)" '[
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
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" MAC_RUNNERS=2 SYS2_UP=yes NOW=1200 GH_REPO=o/r scripts/gate-plan.sh --self-hosted)" = "rs-mac 0 sys2 0" ] ||
	{ echo "gate-branch-test: --self-hosted with 4 rs-mac and 1 sys2 jobs busy: not \"rs-mac 0 sys2 0\"" >&2; exit 1; }
# 12-07: 93 hosted jobs queued or running elsewhere give the self-hosted runners more.
jq -n '[range(93) | {status: "queued", labels: ["ubuntu-latest"]}] | {jobs: .}' >"$XDG_CACHE_HOME/jobs-5.json"
[ "$(env PATH="$XDG_CACHE_HOME/bin:$PATH" MAC_RUNNERS=2 SYS2_UP=yes NOW=1200 GH_REPO=o/r scripts/gate-plan.sh --self-hosted)" = "rs-mac 2 sys2 1" ] ||
	{ echo "gate-branch-test: --self-hosted with no self-hosted job busy: not \"rs-mac 2 sys2 1\"" >&2; exit 1; }
plan "a crowded GitHub, run 6" "hosted rs-mac sys2" GITHUB_RUN_ID=6
[ "$(jq '[.[] | select(.runner != "hosted")] | length' <<<"$jobs")" -gt "$(jq '[.[] | select(.runner != "hosted")] | length' <<<"$idle")" ] ||
	{ echo "gate-branch-test: plan, a crowded GitHub: no more self-hosted jobs than with GitHub idle" >&2; exit 1; }
# --earlier names the earlier gate runs sharing a cache key, and --wait waits while one has its plan or
# a model job left.
earlier() { env PATH="$XDG_CACHE_HOME/bin:$PATH" GH_REPO=o/r GITHUB_RUN_ID=$1 scripts/gate-plan.sh --earlier; }
e6=$(earlier 6) e9=$(earlier 9)
[ "$e6" = "" ] && [ "$e9" = "7 8" ] || { echo "gate-branch-test: --earlier: \"$e6\" for run 6, \"$e9\" for run 9" >&2; exit 1; }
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
echo "gate-branch-test: ok"
