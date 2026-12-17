#!/bin/bash
#   scripts/getting-started.sh
# Runs docs/operator/getting-started.md on this Linux machine as a reader would: every
# `$ ` command of its console blocks, in order, in one shell, from a fresh directory. A command must exit 0,
# or N in a block the page marks <!-- exits: N -->; in a block marked <!-- output: exact --> it must also
# print what the page shows, `rock-solid: waiting:` lines aside. It stops at the first command that does
# not, prints it and the tails of the daemons' logs, lazily unmounts /mnt/rs whoever mounted it and stops
# the daemons. The page downloads the published build of main, but the check is of this checkout, so its
# curl from the release, $U, builds this checkout's HEAD instead, with the SHA256SUMS the page then
# checks (release.yml runs the page's download itself). Like the page, it installs over
# /usr/local/bin/rock-solid and needs Go, sudo, FUSE and an empty /mnt/rs and /var/lib/rock-solid. A
# shell block, or an indented console block, which it would skip, fails it.
# .github/workflows/getting-started.yml runs it on a hosted runner.
set -o pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
page=$repo/docs/operator/getting-started.md
work=$(mktemp -d)

# steps prints a line for each command of the page: its wanted exit code, 1 if its output must match,
# the command, and the output the page shows with its lines joined by \037, separated by tabs.
steps() {
	awk '
		function flush() {
			if (have) print want "\t" exact "\t" cmd "\t" out
			have = 0; out = ""
		}
		/^<!-- exits: [0-9]+ -->$/ { exits = $3; next }
		/^<!-- output: exact -->$/ { exacts = 1; next }
		/^```console$/ { block = 1; want = exits + 0; exact = exacts + 0; exits = exacts = 0; next }
		{ exits = exacts = 0 }
		!block { next }
		/^```$/ { flush(); block = 0; next }
		cont { sub(/^ +/, ""); cmd = cmd " " $0; cont = sub(/ *\\$/, "", cmd); next }
		/^\$ / { flush(); have = 1; cmd = substr($0, 3); cont = sub(/ *\\$/, "", cmd); next }
		have && exact { out = out (out == "" ? "" : "\037") $0 }
	' "$page"
}

failed=
finish() {
	[[ -z $failed ]] || {
		echo "getting-started.sh: $failed" >&2
		for f in "$work"/*/*.log; do
			[[ -e $f ]] && { echo "--- tail of $f"; tail -40 "$f"; }
		done
		mountpoint -q /mnt/rs && sudo umount -l /mnt/rs
		kill $(jobs -p) 2>/dev/null
	}
	rm -rf "$work"
}
trap finish EXIT
trap 'failed="stopped at step $n: $cmd"; exit 124' TERM INT

skipped=$(grep -n -E '^[[:space:]]*```(sh|shell|bash)[[:space:]]*$|^[[:space:]]+```console' "$page")
[[ -z $skipped ]] || { failed="blocks this script would skip: $skipped"; exit 1; }

cd "$work"
n=0
while IFS=$'\t' read -r -u 3 want exact cmd shown; do
	n=$((n + 1))
	[[ $cmd != curl\ *'$U/'* ]] ||
		cmd="(cd $(printf %q "$repo") && CGO_ENABLED=0 go build -trimpath -o $(printf %q "$work")/rock-solid-linux-\$A ./cmd/rock-solid) && sha256sum rock-solid-linux-\$A >SHA256SUMS"
	echo "+ step $n: $cmd"
	if ((exact)); then
		eval "$cmd" >"$work/step.out" 2>&1
		rc=$?
		cat "$work/step.out"
		got=$(grep -v '^rock-solid: waiting:' "$work/step.out")
		shown=$(printf '%s\n' "${shown//$'\037'/$'\n'}" | grep -v '^rock-solid: waiting:')
		[[ $got == "$shown" ]] || {
			diff <(echo "$shown") <(echo "$got")
			failed="step $n printed other than the page shows (diff above, < page, > printed): $cmd"
			exit 1
		}
	else
		eval "$cmd"
		rc=$?
	fi
	[[ $rc == "$want" ]] || { failed="step $n exited $rc, want $want: $cmd"; exit 1; }
done 3< <(steps)
((n)) || { failed="no commands in $page"; exit 1; }
echo "getting-started.sh: all $n steps passed"
