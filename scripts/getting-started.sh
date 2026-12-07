#!/bin/bash
# getting-started.sh: runs docs/operator/getting-started.md on this Linux machine as a reader would: every
# `$ ` command of its console blocks, in order, in one shell, from a fresh directory. It stops at the first
# command whose exit code is not 0 (not N in a block the page marks <!-- exits: N -->), prints it and the
# tails of the daemons' logs, unmounts /mnt/rs and stops the daemons. The page's clone from GitHub clones
# this checkout's HEAD instead. It needs what the page needs (Go, sudo, FUSE) and an empty /mnt/rs and
# /var/lib/rock-solid. .github/workflows/getting-started.yml runs it on a hosted runner.
set -o pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
page=$repo/docs/operator/getting-started.md
work=$(mktemp -d)

# steps prints each command of the page on a line of its own, after its wanted exit code and a tab.
steps() {
	awk '
		/^<!-- exits: [0-9]+ -->$/ { exits = $3; next }
		/^```console$/ { block = 1; want = exits + 0; exits = 0; next }
		{ exits = 0 }
		/^```$/ { block = 0; next }
		!block { next }
		cont { sub(/^ +/, ""); cmd = cmd " " $0 }
		!cont && /^\$ / { cmd = substr($0, 3) }
		!cont && !/^\$ / { next }
		{ cont = sub(/ *\\$/, "", cmd); if (!cont) print want "\t" cmd }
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

cd "$work"
n=0
while IFS=$'\t' read -r -u 3 want cmd; do
	n=$((n + 1))
	cmd=${cmd//https:\/\/github.com\/nvcnvn\/rock-solid.git/$repo}
	echo "+ step $n: $cmd"
	eval "$cmd"
	rc=$?
	[[ $rc == "$want" ]] || { failed="step $n exited $rc, want $want: $cmd"; exit 1; }
done 3< <(steps)
((n)) || { failed="no commands in $page"; exit 1; }
echo "getting-started.sh: all $n steps passed"
