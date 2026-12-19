#!/bin/bash
# Rewrites the issue "Test health" with what each automatic test of scripts/test-health.tsv produced (tools/sweep
# health), and comments on it, mentioning the repository's owner, only when one was below its floor at two daily checks in
# a row. The issue is the oldest labelled test-health, a label only a collaborator can set; the first run opens it, so a
# later issue given the label by mistake is never rewritten.
#   scripts/test-health.sh [-dry-run]
#   scripts/test-health.sh -stale [-dry-run]
# With -stale it watches the watch instead, from another workflow (retriage.yml): it comments once, with the mention, when
# the issue's last check is over 2 days old, or opens the issue again when it is gone after a first run made its label.
# With -dry-run it prints what it would write and changes nothing.
# Reads the ledger from the branch sweep-ledger and job logs through GH_TOKEN (actions: read, issues: write); one that
# does not come leaves its tests marked as unreadable, and the issue is still written.
set -euo pipefail
stale= dry=
for a; do
	case $a in
	-stale) stale=1 ;;
	-dry-run) dry=1 ;;
	*) sed -n '2,12p' "$0" >&2; exit 2 ;;
	esac
done
export GH_TOKEN=${GH_TOKEN:-$(gh auth token)} GITHUB_REPOSITORY=${GITHUB_REPOSITORY:-nvcnvn/rock-solid}
export GITHUB_REPOSITORY_OWNER=${GITHUB_REPOSITORY%%/*}
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
n=$(gh issue list --label test-health --state all --limit 200 --json number -q 'map(.number) | min // empty')
[ -z "$n" ] || gh issue view "$n" --json body -q .body >"$tmp/body.md"
if [ -n "$stale" ]; then
	if [ -z "$n" ] && [ -z "$(gh label list --search test-health --json name -q '.[] | select(.name == "test-health") | .name')" ]; then
		echo "test-health: no first check yet"
		exit 0
	fi
	last=$([ -z "$n" ] || sed -nE 's/^\*\*Last checked: ([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}) UTC.*/\1/p' "$tmp/body.md")
	if [ -n "$last" ] && jq -en --arg d "$last" '($d | strptime("%Y-%m-%d %H:%M") | mktime) > now - 172800' >/dev/null; then
		echo "test-health: last checked $last UTC"
		exit 0
	fi
	# Said once for each last check: the sentence, with its date, is looked for before it is written.
	said="the daily check of the automatic tests has stopped: its last was ${last:-never recorded in this issue}."
	echo "@$GITHUB_REPOSITORY_OWNER $said Until test-health.yml runs again, a test that stops producing goes unnoticed." >"$tmp/said"
	if [ -n "$n" ] && gh issue view "$n" --json body,comments -q '.body, .comments[].body' | grep -F "$said" >/dev/null; then
		echo "test-health: stopped, and told so already"
	elif [ -n "$dry" ]; then
		cat "$tmp/said"
	elif [ -n "$n" ]; then
		gh issue comment "$n" --body-file "$tmp/said"
	else
		gh issue create --title "Test health" --label test-health --body-file "$tmp/said"
	fi
	exit 0
fi
if git fetch -q origin sweep-ledger; then git show FETCH_HEAD:ledger.tsv >"$tmp/ledger.tsv" || rm -f "$tmp/ledger.tsv"; fi
go run ./tools/sweep health -comment "$tmp/comment.md" scripts/test-health.tsv "$tmp/ledger.tsv" "$tmp/body.md"
[ -z "$dry" ] || { echo "--- comment:"; cat "$tmp/comment.md"; exit 0; }
if [ -z "$n" ]; then
	gh label create test-health --force --description "The daily count of what each automatic test produced"
	n=$(gh issue create --title "Test health" --label test-health --body-file "$tmp/body.md" | grep -oE '[0-9]+$')
fi
# The comment first: cut off between the two, the next run says it again rather than never.
[ ! -s "$tmp/comment.md" ] || gh issue comment "$n" --body-file "$tmp/comment.md"
gh issue edit "$n" --body-file "$tmp/body.md"
[ "$(gh issue view "$n" --json state -q .state)" = OPEN ] || gh issue reopen "$n"
