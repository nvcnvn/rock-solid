#!/bin/bash
# env.sh: where the scripts of scripts/dev keep their state and which hosts and key they use. Sourced, it sets the dev_ names
# below; run, it prints main=, state=, repo=, hosts=, key=, box=, lap=, lap2= and ssh= (dev_ssh) lines, which the Python scripts read.
#   dev_main   the repository's main checkout, whichever worktree the script is in
#   dev_state  logs and state, outside git (runs/ under it): RS_DEV_STATE, else Claude Code's folder of the main checkout,
#              ~/.claude/projects/<its path, every / and . a ->/handoff
#   dev_repo   owner/name on GitHub: GITHUB_REPOSITORY, else from the origin remote
#   dev_hosts  the private file of hosts and keys, never in git: RS_DEV_HOSTS, else ~/.config/rock-solid/dev-hosts
#   dev_conf NAME   prints NAME's value there (README.md has the format), nothing when it has none
#   dev_need NAME   the same, or says what is missing and returns 1
#   dev_ssh         the ssh command with the file's key, plain ssh without one. It names the user's config, as ssh then skips the
#                   system's: a VPN client's file there can probe port 22 before each login (NetBird's does), and sshd refuses for a
#                   while an address that opens many connections and never logs in
#   dev_limit SECONDS COMMAND...   runs the command, killing it and what it started after SECONDS (exit 124), as macOS has no
#                   timeout and limactl ignores an alarm
#   dev_gone COMMAND...   asks a guest a question that cannot fail there; true only when ssh or limactl says it has no guest to ask.
#                   A time limit or a signal (124 and up) is no answer, which is never a reason to stop a VM
#   dev_ago SECONDS   the UTC time that long ago, as GitHub writes one
dev_main=$(dirname "$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --path-format=absolute --git-common-dir)")
dev_state=${RS_DEV_STATE:-$HOME/.claude/projects/$(tr /. -- <<<"$dev_main")/handoff}
dev_repo=${GITHUB_REPOSITORY:-$(git -C "$dev_main" remote get-url origin 2>/dev/null | sed -E 's#\.git$##; s#^.*[:/]([^/]+/[^/]+)$#\1#' || true)}
dev_hosts=${RS_DEV_HOSTS:-$HOME/.config/rock-solid/dev-hosts}
mkdir -p "$dev_state/runs"
dev_conf() { [ ! -r "$dev_hosts" ] || awk -v n="$1" -v h="$HOME" '$1 == n { sub(/^[^ \t]+[ \t]+/, ""); sub(/^~/, h); print; exit }' "$dev_hosts"; }
dev_need() {
	local v
	v=$(dev_conf "$1")
	[ -n "$v" ] || { echo "$(basename "$0"): no '$1' line in $dev_hosts; scripts/dev/README.md has its format" >&2; return 1; }
	echo "$v"
}
dev_ssh() {
	local k
	k=$(dev_conf key)
	local f=$HOME/.ssh/config
	[ -r "$f" ] || f=/dev/null
	echo "ssh -F $f${k:+ -i $k -o IdentitiesOnly=yes}"
}
dev_limit() {
	perl -e '$s = shift; defined($p = fork) or exit 127; if (!$p) { setpgrp; exec @ARGV or exit 127 }
		$SIG{ALRM} = sub { kill "KILL", -$p; waitpid $p, 0; exit 124 }; alarm $s; waitpid $p, 0; exit($? & 127 ? 128 + ($? & 127) : $? >> 8)' "$@"
}
dev_gone() {
	local rc=0
	"$@" >/dev/null 2>&1 || rc=$?
	((rc > 0 && rc < 124 || rc == 255))
}
# dev_github <jq arguments>: what poll.py last wrote of GitHub's runs; it fails when that is over 3 minutes old or missing.
dev_github() {
	jq -e --argjson now "$(date +%s)" '$now - .at <= 180' "$dev_state/runs/github.json" >/dev/null 2>&1 && jq "$@" "$dev_state/runs/github.json"
}
dev_ago() {
	local t=$(($(date +%s) - $1))
	date -u -r $t +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d @$t +%Y-%m-%dT%H:%M:%SZ
}
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	printf '%s\n' "main=$dev_main" "state=$dev_state" "repo=$dev_repo" "hosts=$dev_hosts" "key=$(dev_conf key)" "box=$(dev_conf box)" "lap=$(dev_conf lap)" "lap2=$(dev_conf lap2)" "ssh=$(dev_ssh)"
fi
