#!/bin/bash
# Runs scripts/land.sh --check against a throwaway origin, with gh and sleep faked through PATH: a required
# run missing on the commit is dispatched once, and never while the gate's own run is missing.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/gh" <<'EOF'
#!/bin/bash
case "$1 $2" in
"run list") cat "$FAKE/runs" ;;
"workflow run")
	echo "$*" >>"$FAKE/dispatched"
	if [[ -z ${FAKE_IGNORE:-} ]]; then printf '%s\tcompleted\tsuccess\n' "$3" >>"$FAKE/runs"; fi ;;
*) echo "fake gh: $*" >&2; exit 2 ;;
esac
EOF
printf '#!/bin/sh\n' >"$tmp/bin/sleep"
chmod +x "$tmp/bin/gh" "$tmp/bin/sleep"
export PATH=$tmp/bin:$PATH FAKE=$tmp

git init -q --bare "$tmp/origin.git"
git init -q -b main "$tmp/w"
cd "$tmp/w"
git config user.name test && git config user.email test@example.com
mkdir -p .github/workflows internal/node
cp "$repo"/.github/workflows/{gate,posix,maelstrom,getting-started}.yml .github/workflows/
git add . && git commit -q -m main && git remote add origin "$tmp/origin.git" && git push -q origin main
git checkout -q -b change && echo x >internal/node/x.go && git add . && git commit -q -m change
git push -q origin change:gate/t && git checkout -q main
git checkout -q -b cli && mkdir cmd && echo x >cmd/x.go && git add . && git commit -q -m cli
git push -q origin cli:gate/u && git checkout -q main

# expect WANT RUNS DISPATCHES MESSAGE: with RUNS on the commit, land.sh --check of gate/$gate (default t)
# exits WANT, dispatches DISPATCHES workflows and prints MESSAGE.
expect() {
	local got=0 out
	printf '%b' "$2" >"$tmp/runs"
	: >"$tmp/dispatched"
	out=$("$repo"/scripts/land.sh --check "${gate:-t}" 2>&1) || got=$?
	if [[ $got != "$1" || $(wc -l <"$tmp/dispatched") -ne $3 ]] || ! grep -q -F -- "$4" <<<"$out"; then
		echo "land-test: exit $got, $(wc -l <"$tmp/dispatched") dispatched, want $1, $3 and \"$4\": $out" >&2
		exit 1
	fi
}

ok='gate\tcompleted\tsuccess\n'
expect 0 "${ok}posix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "would land"
expect 0 "$ok" 2 "would land"
grep -q -F "workflow run posix --ref gate/t" "$tmp/dispatched"
expect 1 '' 0 "gate is missing"
FAKE_IGNORE=1 expect 1 "$ok" 2 "posix is missing"
expect 1 "${ok}posix\tcompleted\tfailure\ngetting-started\tcompleted\tsuccess\n" 0 "posix is failure"
gate=u expect 0 "${ok}getting-started\tcompleted\tsuccess\n" 0 "would land"
FAKE_IGNORE=1 gate=u expect 1 "$ok" 1 "getting-started is missing"

# Push branches and paths are read as lists on one line or several, quoted or not.
printf 'name: q\non:\n  push:\n    branches:\n      - main\n      - "gate/**"\n    paths: ["cmd/**"]\n' >.github/workflows/q.yml
FAKE_IGNORE=1 gate=u expect 1 "${ok}getting-started\tcompleted\tsuccess\n" 1 "q is missing"
printf 'name: m\non:\n  push:\n    branches: [main]\n    paths: [cmd/**]\n' >.github/workflows/m.yml
gate=u expect 0 "${ok}getting-started\tcompleted\tsuccess\nq\tcompleted\tsuccess\n" 0 "would land"
printf 'name: b\non:\n  push:\n    branches: gate/**\n    paths: [cmd/**]\n' >.github/workflows/b.yml
gate=u expect 1 "$ok" 0 "b.yml: its push's branches is not a list land.sh reads"
