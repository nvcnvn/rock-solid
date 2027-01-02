#!/bin/bash
# Tests the scripts the workflows call for what they decide, in a temporary repository: gate-changes.sh (what a change
# needs), gate-verdict.sh, model-passes.sh, try-part.sh (how a try run is split), models-nightly.sh's plan, the check that
# a step calls a script, workflow-steps.sh, and the tags release.sh refuses.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fail() { echo "workflow-scripts-test: $*" >&2; exit 1; }
# is WHAT WANT GOT
is() { [ "$2" = "$3" ] || fail "$1: \"$3\", want \"$2\""; }

cd "$tmp"
git init -q -b main .
git config user.email t@example.com
git config user.name t
mkdir -p scripts internal/a internal/b docs models/m models/n
cp "$repo"/scripts/gate-changes.sh scripts
printf 'module example.com/m\n\ngo 1.21\n' >go.mod
for p in a b; do echo "package $p" >internal/$p/$p.go; done
echo 'internal/a/**' >scripts/conform-paths
touch models/m/{ci,deep,deep-x}.cfg models/n/deep.cfg scripts/seeds.sh README.md
git add -A && git commit -qm base
git update-ref refs/remotes/origin/main HEAD
# change FILE...: the decision for a commit on top of origin/main that changes FILEs.
change() {
	local f
	git checkout -q --detach origin/main
	for f; do mkdir -p "$(dirname "$f")"; echo x >>"$f"; done
	git add -A && git commit -q --allow-empty -m change
	scripts/gate-changes.sh "$tmp/.git" | paste -s -d' ' -
}
is "a document and a spec" "code=false conform=false" "$(change docs/x.md README.md models/m/m.tla scripts/model-times.tsv)"
is "a package conform does not read" "code=true conform=false" "$(change docs/x.md internal/b/b.go)"
is "a path in conform-paths" "code=true conform=true" "$(change internal/a/a.go)"
is "a script" "code=true conform=false" "$(change scripts/x.sh)"
is "an empty commit, which says nothing of what changed" "code=true conform=true" "$(change)"
! (git checkout -q --detach origin/main && git rm -q scripts/conform-paths && git commit -qm gone && scripts/gate-changes.sh .git) >/dev/null 2>&1 ||
	fail "gate-changes.sh passed with no scripts/conform-paths"
change internal/b/b.go scripts/seeds.sh >/dev/null
is "the files changed" "internal/b/b.go scripts/seeds.sh" "$(paste -s -d' ' .git/changed)"
grep -qx '+x' .git/seeds.diff || fail "seeds.diff has no line of seeds.sh's change"

change models/m/m.tla >/dev/null && mkdir -p docs && git mv internal/a/a.go docs/a.md && git commit -qm moved
is "a file moved out of a conform path" "code=true conform=true" "$(scripts/gate-changes.sh .git | paste -s -d' ' -)"
change docs/x.md >/dev/null
is "a base that is HEAD, its parent instead" "code=false conform=false" "$(scripts/gate-changes.sh .git "$(git rev-parse HEAD)" | paste -s -d' ' -)"
is "a conform path git would quote" "code=true conform=true" "$(change internal/a/é.txt)"

# --ledger: the sweep's ledger from its branch on origin; a failure, with no ledger written, when origin has none or does not answer.
git init -q --bare "$tmp/.git/origin" && git remote add origin "$tmp/.git/origin"
! scripts/gate-changes.sh --ledger .git 2>/dev/null || fail "--ledger passed with no sweep-ledger branch"
[ ! -e .git/ledger.tsv ] || fail "--ledger wrote one it could not read"
git push -q origin "$(git commit-tree -m ledger "$(printf '100644 blob %s\tledger.tsv\n' "$(echo row | git hash-object -w --stdin)" | git mktree)"):refs/heads/sweep-ledger"
scripts/gate-changes.sh --ledger .git && is "the sweep's ledger" row "$(cat .git/ledger.tsv)"
git remote remove origin

# verdict WANT LINE...: gate-verdict.sh on the jobs' lines, each a job, its result and whether its plan is empty.
verdict() {
	local want=$1 got=pass
	shift
	JOBS=$(printf '%s\n' "$@") "$repo/scripts/gate-verdict.sh" >/dev/null 2>&1 || got=fail
	is "verdict of $(printf '"%s" ' "$@")" "$want" $got
}
verdict pass "lint success" "seeds success false" "models skipped true"
verdict pass "lint success" "seeds success true"
for r in failure cancelled skipped ""; do
	verdict fail "lint $r" "seeds success false"
	verdict fail "lint success" "seeds $r false" "models success false"
	verdict fail "lint success" "seeds success false" "models $r"
done
for r in failure cancelled ""; do verdict fail "lint success" "models $r true"; done
verdict fail ""
verdict fail " "
# The jobs of a run whose stage 1 failed, or was cancelled before the first job: stage 2 is skipped, its plans never made or not empty.
verdict fail "changes success" "lint success" "seeds failure false" "first failure" "test skipped false" "more-seeds skipped false" "plan skipped" "more-models skipped false"
verdict fail "changes success" "lint success" "seeds success false" "first skipped" "test skipped true" "more-seeds skipped false" "plan skipped" "more-models skipped false"

printf 'ok   m/ci.cfg: 5s\nFAIL m/ci-b.cfg: over\nok   n/neg.cfg: violates X\n' >models.log
passes() { rm -rf pass; "$repo/scripts/model-passes.sh" models.log "$@"; for f in pass/*/result; do echo "$f=$(cat "$f")"; done | paste -s -d'|' -; }
is "passes by the configurations' places" "pass/0/result=ok   m/ci.cfg: 5s|pass/2/result=ok   n/neg.cfg: violates X" "$(passes m/ci.cfg m/ci-b.cfg n/neg.cfg)"
is "passes in the log's order" "pass/0/result=ok   m/ci.cfg: 5s|pass/1/result=ok   n/neg.cfg: violates X" "$(passes)"

printf '#!/bin/bash\n' >scripts/models.sh && chmod +x scripts/models.sh # it is asked to fetch its jar
# part SHARD SHARDS COMMAND: what the part runs, RS_WRAP printing it.
part() { SHARD=$1 SHARDS=$2 RS_WRAP=echo "$repo/scripts/try-part.sh" "$3" | grep -v '^part [0-9]* of [0-9]* passed$' | tail -1; }
is "go test's first part" "env A=1 go test -count=1 example.com/m/internal/a" "$(part 0 2 'A=1 go test -count=1 ./internal/...')"
is "go test's second part" "env go test example.com/m/internal/b" "$(part 1 2 'go test ./internal/a ./internal/b')"
is "a part past the packages" "no package in this part" "$(part 2 3 'go test ./internal/...')"
is "the gate's tests, the raft fork's in the first part" "env scripts/gate-test.sh ./third_party/raft example.com/m/internal/a" \
	"$(part 0 2 'scripts/gate-test.sh ./internal/... ./third_party/raft')"
is "the gate's rest, which is not split" "no package in this part" "$(part 1 2 'scripts/gate-test.sh rest')"
is "seeds.sh, which splits its own seeds" "env scripts/seeds.sh TestA" "$(part 1 2 'scripts/seeds.sh TestA')"
is "another command's second part" "only the first part runs scripts/lint.sh" "$(part 1 2 scripts/lint.sh)"
printf 'm/ci.cfg\t100\nm/neg-x.cfg\t50\nn/ci.cfg\t40\n' >scripts/model-times.tsv
touch models/m/neg-{x,y}.cfg models/n/ci.cfg
# models WHAT WANT SHARD SHARDS COMMAND
models() { is "models.sh $1" "$2" "$(part "$3" "$4" "$5" 2>/dev/null)"; }
models "first part, the unlisted configuration" "env A=1 scripts/models.sh ci m/neg-y.cfg" 0 2 'A=1 scripts/models.sh ci m models/n/ci.cfg'
models "second part, the rest, one named twice" "env scripts/models.sh ci m/ci.cfg m/neg-x.cfg n/ci.cfg" 1 2 'scripts/models.sh ci m models/n/ci.cfg n'
# A sort that orders otherwise in any locale but C.
mkdir sortbin && printf '#!/bin/bash\n[ "${LC_ALL:-}" = C ] || set -- -r "$@"\nexec %s "$@"\n' "$(command -v sort)" >sortbin/sort && chmod +x sortbin/sort
PATH=$PWD/sortbin:$PATH models "two of one length, the same split in every locale" "env scripts/models.sh ci m/neg-y.cfg" 0 2 'scripts/models.sh ci m/neg-y.cfg m/neg-z.cfg'
models "every model by default, one without negatives once" "env scripts/models.sh ci m/neg-x.cfg n/ci.cfg" 2 3 scripts/models.sh
models "a model that is not there" "env scripts/models.sh ci gone" 0 2 'scripts/models.sh ci gone'
models "a part past the configurations" "no configuration in this part" 1 2 'scripts/models.sh ci m/ci.cfg'
models "in one part, as it is" "env scripts/models.sh ci m" 0 1 'scripts/models.sh ci m'
models "in another mode" "only the first part runs scripts/models.sh sim m" 1 2 'scripts/models.sh sim m'
# A gate-plan.sh whose --passes prints $PASSES.
printf '#!/bin/bash\ncase $1 in\n--passes) echo "$PASSES" ;;\nesac\n' >scripts/gate-plan.sh && chmod +x scripts/gate-plan.sh
partpasses() { PASSES=$1 SHARD=2 "$repo/scripts/try-part.sh" --passes models.log 'scripts/models.sh ci m'; }
is "a part's passes, for the workflow to join" 'passes2={"keys":["k"]},{"keys":["l"]}' "$(partpasses '[{"keys":["k"]},{"keys":["l"]}]')"
is "a part with no pass" "passes2=" "$(partpasses '[]')"
rm scripts/gate-plan.sh
printf '#!/bin/bash\necho "testing: warning: no tests to run"\n' >wrap && chmod +x wrap
! RS_WRAP=./wrap "$repo/scripts/try-part.sh" 'go test -run TestGone ./internal/a' >/dev/null || fail "a -run filter that matches no test passed"

plan() { "$repo/scripts/models-nightly.sh" plan "$@" 2>/dev/null | paste -s -d' ' - || true; }
is "the nightly's plan" 'models=["m","n"] deep=["m/deep-x.cfg","m/deep.cfg","n/deep.cfg"]' "$(plan)"
is "a dispatch's globs" 'models=["m","n"] deep=["m/deep-x.cfg","n/deep.cfg"]' "$(plan 'models/m/deep-*.cfg' n/deep.cfg)"
is "a configuration that is not deep" "" "$(plan m/ci.cfg)"

# deep WANT STUB: whether models-nightly.sh deep leaves a result when models.sh does STUB; it must fail when it leaves none.
deep() {
	local got=pass
	printf '#!/bin/bash\n%s\n' "$2" >scripts/models.sh && chmod +x scripts/models.sh
	mkdir -p deep-passed && echo 'ok   stale' >deep-passed/result
	"$repo/scripts/models-nightly.sh" deep m/deep.cfg >/dev/null 2>&1 || got=fail
	[ $got = fail ] || [ "$(cat deep-passed/result)" = 'ok   m/deep.cfg: 5s' ] || got="pass with $(cat deep-passed/result)"
	[ $got = pass ] || [ ! -e deep-passed/result ] || got="fail, its result kept"
	is "models-nightly.sh deep, models.sh doing: $2" "$1" "$got"
}
deep pass 'echo "ok   m/deep.cfg: 5s"; echo "1 of 1"'
deep fail 'echo "FAIL m/deep.cfg: over"; exit 1'
deep fail 'echo "ok   m/deep.cfg: 5s"; exit 1'
printf '#!/bin/bash\necho models/m/m.tla\n' >scripts/models.sh
echo 1 >models/m/m.tla && key=$("$repo/scripts/models-nightly.sh" key m/deep.cfg)
echo 2 >models/m/m.tla && [ "$key" != "$("$repo/scripts/models-nightly.sh" key m/deep.cfg)" ] || fail "a deep pass's key leaves its spec out"
# A download that fails twice is tried again; one that always fails ends the script, with the waits between its five tries.
mkdir bin && printf '#!/bin/bash\necho "$1" >>waits\n' >bin/sleep && chmod +x bin/sleep
fetched() { rm -f tries waits; printf '#!/bin/bash\n[ "$1" = fetch ] || exit 9\necho >>tries; [ "$(grep -c "" tries)" -gt %s ]\n' "$1" >scripts/models.sh; PATH=$PWD/bin:$PATH "$repo/scripts/models-fetch.sh" 2>/dev/null; echo "$? $(paste -s -d' ' waits)"; }
is "a download that fails twice" "0 5 15" "$(fetched 2)"
is "a download that always fails" "1 5 15 30 60" "$(fetched 99)"
rm -f tries && printf '#!/bin/bash\n[ "$1" != fetch ] || { echo >>tries; [ "$(grep -c "" tries)" = 2 ] && touch jar; exit; }\n[ -e jar ] && echo "with the jar"\n' >scripts/models.sh
is "try-part.sh, a download that fails once" "with the jar" "$(PATH=$PWD/bin:$PATH "$repo/scripts/try-part.sh" scripts/models.sh 2>/dev/null | grep jar)"
printf '#!/bin/bash\n[ "$1" != fetch ] || exit 0\necho "ok   m/ci.cfg: 1s"\nexit 7\n' >scripts/models.sh
! "$repo/scripts/try-part.sh" scripts/models.sh >/dev/null || fail "try-part.sh lost models.sh's failure"
is "the raft fork in the second part" "env scripts/gate-test.sh example.com/m/internal/b" "$(part 1 2 'scripts/gate-test.sh ./internal/... ./third_party/raft')"

# gotest WANT BAD ARG...: gate-test.sh on Linux with a go whose runs holding BAD fail, or with BAD none:X name no test.
cp "$repo/scripts/gate-test.sh" scripts
printf '#!/bin/bash\ngo raft\n' >scripts/raft-tests.sh
mkdir gobin && cat >gobin/go <<'EOF'
#!/bin/bash
case "$*" in
"env GOOS") echo linux ;;
"test -list . ./broken") echo "FAIL ./broken [build failed]"; exit 1 ;;
"test -list . "*) printf '%s\n' Test{A,B,C,D,Long,Longer} FuzzX ExampleY BenchmarkZ "ok  	m	0.1s" ;;
"list -e "*) shift 2; for p; do echo "example.com/m/${p#./}"; done ;;
*) echo "${RS_CRASH_SEED:+seed $RS_CRASH_SEED }$*" >>calls
	if [[ $BAD == "one gone" && "$*" == *TestRecorder* ]]; then
		[[ "$*" == *TestRings* ]] && echo "--- PASS: TestRingsLeaveALateLoopsDump (0.00s)" || echo "testing: warning: no tests to run"
	fi
	[[ $BAD != none:* || "$*" != *"${BAD#none:}"* ]] || echo "testing: warning: no tests to run"
	[[ -z $BAD || "${RS_CRASH_SEED:+seed $RS_CRASH_SEED }$*" != *"$BAD"* ]] ;;
esac
EOF
chmod +x scripts/*.sh gobin/go
gotest() {
	local want=$1 bad=$2 got=pass
	shift 2
	: >calls
	BAD=$bad PATH=$PWD/gobin:$PATH scripts/gate-test.sh "$@" >/dev/null 2>&1 || got=fail
	is "gate-test.sh $* with \"$bad\" bad" "$want" "$got $(wc -l <calls | tr -d ' ')"
}
gotest "pass 3" "" ./cmd/rock-solid
gotest "pass 4" "" ./internal/driver/uring ./third_party/raft
# A package in parts: every test, fuzz and example in exactly one part, one nobody timed too, the long ones apart; what runs beside a package with its first part.
printf './internal/a\tTestLong\t50\n./internal/a\tTestLonger\t60\n./internal/b\tTestA\t900\n' >scripts/test-times.tsv
names() { PATH=$PWD/gobin:$PATH scripts/gate-test.sh --names "$1" 2>/dev/null; }
is "the parts of a package" "ExampleY FuzzX TestA TestB TestC TestD TestLong TestLonger" "$(for i in 1 2 3; do names "./internal/a#$i/3"; done | sort | paste -s -d' ' -)"
for i in 1 2; do is "a long test in part $i of 2" 1 "$(names "./internal/a#$i/2" | grep -c Long)"; done
for p in '#0/2' '#3/2' '#1/0' '#x/2' '#1'; do ! names "./internal/a$p" || fail "gate-test.sh took the part $p"; done
! names "./broken#1/2" && ! names "./internal/a#9/9" || fail "gate-test.sh passed a part it can't list, or one with no test"
gotest "fail 0" "" "./broken#1/2"
gotest "pass 1" "" "./internal/a#2/2"
grep -qF -- "-run ^(" calls && grep -q ' ./internal/a$' calls || fail "gate-test.sh ran for a part: $(cat calls)"
gotest "fail 1" "none:-run" "./internal/a#2/2"
gotest "pass 3" "" "./cmd/rock-solid#1/2"
gotest "pass 1" "" "./cmd/rock-solid#2/2"
gotest "pass 3" "" ./internal/b "./internal/a#1/2" "./internal/a#2/2"
gotest "fail 1" "-timeout" ./cmd/rock-solid
gotest "fail 2" "-race" ./cmd/rock-solid
gotest "fail 2" "none:-race" ./cmd/rock-solid
gotest "fail 3" "seed 3" ./internal/driver/uring ./third_party/raft
gotest "fail 4" "raft" ./internal/driver/uring ./third_party/raft
! BAD="one gone" PATH=$PWD/gobin:$PATH scripts/gate-test.sh ./cmd/rock-solid >/dev/null 2>&1 || fail "gate-test.sh passed with one of the two race tests gone"
KEEP_GOING=1 gotest "fail 4" "-timeout" ./internal/driver/uring ./third_party/raft

printf '#!/bin/bash\necho "FAIL x"\nexit 3\n' >scripts/conform.sh && cp "$repo/scripts/conform-part.sh" scripts && chmod +x scripts/conform.sh
for c in "sweep 0-12" "plants rest1"; do
	# shellcheck disable=SC2086
	! scripts/conform-part.sh gate $c >/dev/null 2>&1 || fail "conform-part.sh gate $c lost conform.sh's failure"
done

# rerun WANT LOG: what rerun.sh, for retry.yml, does with a run whose failed step printed LOG, "-" for a log that can't be read.
mkdir ghbin && cat >ghbin/gh <<'EOF'
#!/bin/bash
case "$*" in
"run view 7 --attempt 1 --log-failed") [ "$LOG" != - ] && printf 'job\tstep\t2026-12-24T01:00:00.0Z %s\n' "$LOG" ;;
"run rerun 7 --failed") echo rerun ;;
*) exit 2 ;;
esac
EOF
printf '#!/bin/sh\n' >ghbin/sleep && chmod +x ghbin/*
rerun() {
	local got
	got=$(LOG=$2 PATH=$PWD/ghbin:$PATH "$repo/scripts/rerun.sh" 7 2>/dev/null) || got="fails"
	[[ $got != *"not rerun, as it lost data"* ]] || got="lost ${got##*: }"
	is "rerun.sh after \"$2\"" "$1" "$got"
}
rerun rerun "E: Unable to fetch some archives"
for c in pgbench-kills:lapse:{commits,recovery,amcheck} pgbench-kills:daemon-update:commits pgbench-kills:late-synced fsstress-kills:short:tree; do
	rerun "lost $c" "failed: $c (why)"
	rerun "lost $c" "FAILED: $c"
done
for c in pgbench-kills:lapse:kills pgbench-kills:late-read:void fsstress-kills:short:end eof; do rerun rerun "failed: $c (why)"; done
rerun fails -
is "rerun.sh --losses" pgbench-kills:both:commits "$(LOG="FAILED: pgbench-kills:both:commits" PATH=$PWD/ghbin:$PATH "$repo/scripts/rerun.sh" --losses 7 1)"

# workflow-steps.sh, over a workflow of one step: STEP, its run: value, passes or prints SAYS.
cp "$repo/scripts/workflow-steps.sh" scripts
printf '#!/bin/bash\n# Does it:\n#   scripts/does.sh [x]\nscripts/mute.sh\n' >scripts/does.sh
printf '#!/bin/bash\n# Does it.\nscripts/mute.sh\n' >scripts/mute.sh
chmod +x scripts/*.sh
step() {
	local got rc=0
	printf 'defaults:\n  run:\n    shell: bash\njobs:\n  a:\n    steps:\n      - if: always()\n        run: %s\n        env:\n          A: 1\n      - run: scripts/does.sh\n' "$2" >w.yml
	got=$(scripts/workflow-steps.sh w.yml 2>&1) || rc=$?
	if [ -z "$1" ]; then [ $rc = 0 ] || fail "workflow-steps refused \"$2\": $got"; else [[ $rc != 0 && $got == *"$1"* ]] || fail "workflow-steps on \"$2\": $rc \"$got\", want \"$1\""; fi
}
nl=$'\n          '
step "" 'scripts/does.sh $X >>"$GITHUB_OUTPUT"'
step "" 'if [ -e /dev/vmclock0 ]; then sudo chmod a+r /dev/vmclock0; fi'
step "" 'gh run cancel "$GITHUB_RUN_ID"'
step "" "|${nl}sudo apt-get update -q${nl}sudo apt-get install \\${nl}  a \\${nl}  b"
step "a run: step of 4 lines" "|${nl}a=1${nl}b=2${nl}${nl}c=3${nl}scripts/does.sh"
step "runs a tool itself" 'go test ./...'
step "runs a tool itself" "|${nl}set -f${nl}x=\$(gh run list)"
step "scripts/mute.sh does not say" scripts/mute.sh
step "scripts/gone.sh is no script" scripts/gone.sh
for c in 'bash -c "go test ./..."' '"go test ./..."' "'go test ./...'" 'x=`gh run list`' 'go test ./...; gh run cancel "$GITHUB_RUN_ID"' \
	"scripts/does.sh &&${nl}go test ./..." "${nl}go test ./..."; do step "runs a tool itself" "$c"; done
for h in '| # why' '|2'; do step "a run: step of 4 lines" "$h${nl}a=1${nl}b=2${nl}c=3${nl}scripts/does.sh"; done
step "" "|${nl}# go test runs in the script${nl}scripts/does.sh"
printf 'jobs:\n  a:\n    steps:\n      - { if: always(), run: go test ./... }\n' >w.yml
! scripts/workflow-steps.sh w.yml 2>/dev/null || fail "workflow-steps passed a step in braces"
mkdir -p .github/workflows .github/actions/x
printf 'jobs:\n  a:\n    steps:\n      - run: scripts/does.sh\n' >.github/workflows/a.yml
printf 'jobs:\n  a:\n    steps:\n      - run: go test ./...\n' >.github/workflows/b.yaml
printf 'runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n' >.github/actions/x/action.yml
for f in b.yaml action.yml; do
	{ scripts/workflow-steps.sh 2>&1 || true; } | grep -q "$f:.*runs a tool itself" || fail "workflow-steps does not read $f"
done

# release WANT TAG: whether release.sh takes TAG
cp "$repo/scripts/release.sh" scripts
release() {
	local got=taken
	GITHUB_REF_TYPE=tag GITHUB_REF_NAME=$2 GITHUB_EVENT_NAME=push scripts/release.sh names >/dev/null 2>release.err || got=refused
	is "tag $2: $(cat release.err)" "$1" $got
}
mkdir -p internal/testenv
printf 'package testenv\n\nvar rewrite = flag.Bool("frozen.update", false, "")\n' >internal/testenv/frozen.go
for t in v0.1.0 v0.1.0-rc.1 v1.2.3; do release refused $t; done
grep -q 'internal/testenv/frozen.go:3:' release.err || fail "release.sh does not say where the flag is: $(cat release.err)"
for t in v0.0.0-test.1 v0.0.0-edge; do release taken $t; done
echo 'package testenv' >internal/testenv/frozen.go
release taken v0.1.0

# What decides whether conform runs was in gate.yml, whose every change ran it.
grep -qx scripts/gate-changes.sh "$repo/scripts/conform-paths" || fail "a change to gate-changes.sh runs no conformance check"
echo "workflow-scripts-test: ok"
