#!/bin/bash
# waits-selftest.sh: waits.py in a throwaway repository: the time from a commit's author date to main, from a cloud report to the next commit on its
# work, the ships that went unchecked, a failed gate once though each lane of its batch has a finding, and rs-test idle only while it was up.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
export HOME=$T/home RS_DEV_STATE=$T/top/state RS_DEV_HOSTS=$T/hosts RS_DEV_MACHINES=$T/machines GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null TZ=UTC
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
fail=0
has() { grep -qE -- "$2" <<<"$out" || { echo "FAIL $1: no /$2/ in"; printf '%s\n' "$out" | sed 's/^/     /'; fail=1; }; }
mkdir -p "$HOME" "$T/r/scripts" "$RS_DEV_STATE/runs"; printf 'mac self 12 52 - -\nrs-test vm 6 14 - -\n' >"$T/machines"; touch "$T/hosts"
git init -q -b main "$T/r"; cp -R "$here" "$T/r/scripts/dev"; cd "$T/r" || exit
now=$(date +%s); start=$((now / 60 * 60 - 86400))
when() { date -u -r $((start + $1 * 3600)) "+%Y-%m-%dT%H:%M${2:-}" 2>/dev/null || date -u -d @$((start + $1 * 3600)) "+%Y-%m-%dT%H:%M${2:-}"; } # when HOURS [MORE]: that long after the start
commit() { git add -A; GIT_AUTHOR_DATE="$((start + $1 * 3600)) +0000" GIT_COMMITTER_DATE="$((start + ${3:-$1} * 3600)) +0000" git commit -qm "$2" --allow-empty; } # commit WRITTEN SUBJECT [COMMITTED]
landed() { GIT_COMMITTER_DATE="$((start + $1 * 3600)) +0000" git update-ref --create-reflog -m "update by push" refs/remotes/origin/main "${2:-main}"; } # landed HOUR [COMMIT]
commit -9 base; landed -8
# Two commits written at 1 and 3 land at 5; one written before the last landing, at 2, lands at 12.
commit 1 one 4; commit 3 two 4; landed 5; commit 2 three 11; landed 12
# A session reports at 6, its work goes on at 8 as a copy; another at 7, whose next commit stands on it at 10; one that works still; one nobody took up.
session() { git checkout -q -B "$1" main~3; echo "$1" >"$1"; commit "$2" "$1"; echo "${4:-READY}" >CLOUD-REPORT.md; commit "$3" "$1: the report"; git update-ref "refs/remotes/origin/cloud/$1" HEAD; }
session copied 5 6; git checkout -q -B lane main; echo copied >copied; commit 5 copied 8
session stacked 6 7; git rm -q CLOUD-REPORT.md; commit 10 'more on it'; git update-ref refs/remotes/origin/cloud/stacked HEAD
session works 6 7 'RUNNING since 6'; session alone 8 9; git checkout -q main
printf '%s x1: shipped abc as gate/x1 on main def, reviewed at abc\n%s x1: gate/x1 landed\n%s x2: shipped abc as gate/x2 on main def, reviewed at abc, unchecked: a page\n' "$(when 2 :00+0000)" "$(when 4 :00+0000)" "$(when 5 :00+0000)" >"$RS_DEV_STATE/runs/lanes.log"
{ printf 'time\tcase\twho\ttext\n'; for l in x1 x2 b1; do printf '%s\tgates\t%s\tgate/b1 FAILED gate: why\n' "$(when 6 :00+0000)" "$l"; done; } >"$RS_DEV_STATE/findings.tsv"
for h in 7 8 9; do printf '%s\tquiet\tx1\tno sign of life\n' "$(when $h :00+0000)"; done >>"$RS_DEV_STATE/findings.tsv"
# A run waits from 0 to 10; rs-test, of which nothing is known before 2, is up from 2 to 5.
printf 'asked\tstarted\twaited\trunner\tcpu\tmem\tworktree\tcommand\n%s\t%s\t36000\thosted\t2\t4\tx\ttrue\n' "$start" $((start + 36000)) >"$RS_DEV_STATE/runs/run-queue.tsv"
printf 'time\tmachine\tanswers\n%s\trs-test\t1\n%s\trs-test\t0\n' $((start + 7200)) $((start + 18000)) >"$RS_DEV_STATE/runs/answers.tsv"
out=$(scripts/dev/waits.py "$(when 0)" "$(when 24)" 2>&1)
has "author date to main" '^landings: .* median 4\.0 h, p90 10\.0 h of 3$'
has "report to the next commit" '^cloud: .* median 3\.0 h, p90 3\.0 h of 2; 1 more have none yet$'
has "ships" '^lanes: shipped to landed median 2\.0 h of 1; 1 of 2 ships went --unchecked$'
has "rs-test" '^  rs-test: .*idle 3\.0 h '
[ "$(grep -c '^failed gate' <<<"$out")" = 1 ] || { echo "FAIL a gate is listed for each lane of it: $out"; fail=1; }
has "the failed gate" '^failed gate: .* x1, x2, b1: gate/b1 FAILED gate: why$'; has "what came again" '^found 3 times: quiet, x1: no sign of life'
[ $fail = 0 ] && echo "waits-selftest: ok"
exit $fail
