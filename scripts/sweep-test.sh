#!/bin/bash
# Checks scripts/sweep-next.sh and sweep-record.sh offline, in a clone of this repository whose origin is a bare
# repository of the test's own, with curl (the open sweep issues) and gh stubbed.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
die() { echo "sweep-test: $*" >&2; exit 1; }
mkdir "$tmp/bin"
git clone -q "$root" "$tmp/repo" 2>/dev/null
git init -q --bare "$tmp/origin.git"
git -C "$tmp/repo" remote set-url origin "$tmp/origin.git"
cp "$root"/scripts/*.sh "$tmp/repo/scripts/"
cp "$root"/tools/sweep/*.go "$tmp/repo/tools/sweep/"
printf '#!/bin/bash\necho "3 TestA TestB"\n' >"$tmp/repo/scripts/sweep-follow.sh"
printf '#!/bin/bash\necho "{\\"items\\": [{\\"title\\": \\"sweep: TestKnown fails at abc\\"}]}"\n' >"$tmp/bin/curl"
# The first gh call of a record job finds that another lane has pushed a row meanwhile.
cat >"$tmp/bin/gh" <<'GH'
#!/bin/bash
echo "$*" >>"$TMP/gh.log"
if [ -s "$TMP/rival" ]; then
	git clone -q -b sweep-ledger "$TMP/origin.git" "$TMP/other"
	cat "$TMP/rival" >>"$TMP/other/ledger.tsv"
	git -C "$TMP/other" -c user.name=t -c user.email=t@t commit -qam rival
	git -C "$TMP/other" push -q origin sweep-ledger
	rm "$TMP/rival"
fi
case $1$2 in issuecreate | issuecomment) cat >/dev/null ;; esac
GH
chmod +x "$tmp"/bin/* "$tmp/repo/scripts/sweep-follow.sh"
cd "$tmp/repo"
export PATH="$tmp/bin:$PATH" TMP="$tmp" GH_TOKEN=t GITHUB_API_URL=http://none GITHUB_REPOSITORY=o/r GITHUB_SERVER_URL=http://none GITHUB_RUN_ID=7
GITHUB_SHA=$(git rev-parse HEAD)
export GITHUB_SHA
ledger() { git -C "$tmp/origin.git" show sweep-ledger:ledger.tsv; }
row() { printf '2026-12-09T00:00:00Z\t%s\t%s\t1000\t1\t10.0\t%s\t%s\n' "$1" "$2" "$3" "${4:--}"; }
base=$((1 << 29))

plan=$(scripts/sweep-next.sh)
[ "$(jq length <<<"$plan")" = 32 ] || die "with no ledger and recent changes the plan is not 16 parts of each kind: $plan"
jq -e '(.[0] | .tests == "" and .scale == 1 and .shard == 0 and .shards == 16) and (.[1] | .tests == "TestA TestB" and .scale == 3) and .[0].range != .[1].range and ([.[].row] | unique | length) == 32' \
	<<<"$plan" >/dev/null || die "the two kinds of part do not alternate, or share a row: $plan"

# A cancelled run: parts 0 and 2 finished, the second with a failing test, part 1 left nothing.
PARTS="[{\"row\": $base}, {\"row\": $((base + 1))}, {\"row\": $((base + 2))}]"
export PARTS
for i in 0 2; do mkdir -p "parts/sweep-part-$((base + i))"; done
echo "ok internal/x TestX: part 0/16 of 1600 seeds in 9 s" >"parts/sweep-part-$base/seeds.log"
echo "60 4 0" >"parts/sweep-part-$base/meta"
printf '    x.go:1: replay: go test ./internal/x -run ^TestX$ -seed 41\nFAIL internal/x TestX over part 2/16 of 1600 seeds\n' >"parts/sweep-part-$((base + 2))/seeds.log"
echo "60 4 1" >"parts/sweep-part-$((base + 2))/meta"
git clone -q "$tmp/origin.git" "$tmp/seed" 2>/dev/null
git -C "$tmp/seed" checkout -q --orphan sweep-ledger
row old 5 ok >"$tmp/seed/ledger.tsv"
git -C "$tmp/seed" add ledger.tsv
git -C "$tmp/seed" -c user.name=t -c user.email=t@t commit -qm first
git -C "$tmp/seed" push -q origin sweep-ledger
row rival $((1 << 30)) ok >"$tmp/rival"
scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "recording two finished parts failed: $(cat "$tmp/out")"
got=$(ledger | cut -f3,4,7,8 | tr '\t\n' '  ')
want="5 1000 ok - $((1 << 30)) 1000 ok - $base 100 ok - $((base + 2)) 0 fail TestX@41 "
[ "$got" = "$want" ] || die "the ledger holds \"$got\", want \"$want\""
[ "$(grep -c '^issue create' "$tmp/gh.log")" = 1 ] || die "one failing test opened not one issue: $(cat "$tmp/gh.log")"

scripts/sweep-next.sh | jq -e --argjson b "$base" '[.[] | select(.scale == 1) | .row] | .[:14] == [range($b + 1; $b + 16)] - [$b + 2] and length == 30' >/dev/null ||
	die "the next run does not sweep the parts the cancelled one did not finish: $(scripts/sweep-next.sh)"

git worktree remove --force ledger
PARTS="[{\"row\": $base}]"
! scripts/sweep-record.sh -parts parts >"$tmp/out" 2>&1 || die "a finished part the plan lacks was dropped in silence: $(cat "$tmp/out")"
grep -q "2 parts were uploaded and 1 recorded" "$tmp/out" || die "the dropped part is not named: $(cat "$tmp/out")"
