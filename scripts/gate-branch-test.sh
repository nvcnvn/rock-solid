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
# gh lists the cached passes in $XDG_CACHE_HOME/passed and nothing else, systemctl answers SYS2_UP,
# date says NOW.
mkdir -p "$XDG_CACHE_HOME/bin"
printf '#!/bin/sh\n[ "$1" != cache ] || cat "$XDG_CACHE_HOME/passed"\n' >"$XDG_CACHE_HOME/bin/gh"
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
jq -r '.[].keys | fromjson[]' <<<"$jobs" >"$XDG_CACHE_HOME/passed"
configs=0 plan "every pass cached" ""
[ "$jobs" = "[]" ] || { echo "gate-branch-test: plan, every pass cached: $jobs" >&2; exit 1; }
echo "gate-branch-test: ok"
