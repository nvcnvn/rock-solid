#!/bin/bash
# env.sh: where the scripts of scripts/dev keep their state and which hosts and key they use. Sourced, it sets the dev_ names
# below; run, it prints main=, shipping=, state=, repo=, cloud=, hosts=, key= and ssh= (dev_ssh) lines and one a machine, which the Python scripts read (machines.py).
#   dev_cloud  1 on a cloud session's machine, else empty: Claude Code sets CLAUDE_CODE_REMOTE=true there and nowhere else, and a session of
#              the Mac driven from a phone has none. RS_DEV_CLOUD, empty or 1, says it instead, for the tests. There, the list of machines is
#              this one alone, the ledger is cloud-res.py, and what only the coordinator's Mac may do refuses (dev_refuse)
#   dev_main   the repository's main checkout, whichever worktree the script is in
#   dev_state  logs and state, outside git (runs/ under it): RS_DEV_STATE, else Claude Code's folder of the main checkout,
#              ~/.claude/projects/<its path, every / and . a ->/handoff
#   dev_repo   owner/name on GitHub: GITHUB_REPOSITORY, else from the origin remote
#   dev_hosts  the private file of hosts and keys, never in git: RS_DEV_HOSTS, else ~/.config/rock-solid/dev-hosts
#   dev_who    what a run is called by, in try/ branches and the tables: the worktree's folder, but on a cloud machine, where every
#              session's is the same, its branch
#   dev_keep_log NAME   on a cloud machine, copies what the script prints from here on to runs/logs/<time>-NAME.log, kept a week: the session that
#              started it may end, or be paused, before it does
#   dev_conf NAME   prints NAME's value there (README.md has the format), nothing when it has none
#   dev_need NAME   the same, or says what is missing and returns 1
#   dev_ssh         the ssh command with the file's key, plain ssh without one. It names the user's config, as ssh then skips the
#                   system's: a VPN client's file there can probe port 22 before each login (NetBird's does), and sshd refuses for a
#                   while an address that opens many connections and never logs in
#   dev_machines [REACH...]   the names in the list of machines (the file machines, or RS_DEV_MACHINES), of those reaches or all
#   dev_machine NAME COLUMN   its value there: reach cpu gb runners fleet ssh
#   dev_ssh_to NAME, dev_host NAME   the ssh command to a machine, and its destination: nothing when dev-hosts has no line for it
#   dev_fleet       the list as tools/fleet reads it: name cpu gb reserve policy, then local or the ssh command
#   dev_room NAME   what a shell on the machine runs before ~/runs/res: it takes what runs outside that ledger off its capacity, and defines
#                   room, which prints what is free now. boxrun.sh places by it; env.sh room NAME prints it for the others (machines.py)
#   dev_github JQ-ARGUMENTS...   what is known of GitHub's runs (poll.py); it fails when that is over 3 minutes old
#   dev_limit SECONDS COMMAND...   runs the command, killing it and what it started after SECONDS (exit 124), as macOS has no
#                   timeout and limactl ignores an alarm
#   dev_gone COMMAND...   asks a guest a question that cannot fail there; true only when ssh or limactl says it has no guest to ask.
#                   A time limit or a signal (124 and up) is no answer, which is never a reason to stop a VM
#   dev_ago SECONDS   the UTC time that long ago, as GitHub writes one
dev_cloud=${RS_DEV_CLOUD-$([ "${CLAUDE_CODE_REMOTE:-}" != true ] || echo 1)}
dev_refuse() {
	echo "$1: this is for the coordinator, on the Mac, and nothing was done: a cloud session checks its work and pushes its cloud/ branch (scripts/dev/README.md, \"On a cloud machine\")" >&2
	exit 2
}
case $dev_cloud:$(basename -- "$0") in
1:land-after.sh | 1:loops.sh | 1:preempt-loop.sh | 1:night-dispatch.sh | 1:rs-ci.sh | 1:rs-test.sh | 1:mac-runners.sh | 1:cloudwait.sh | 1:cloudbrief.sh) dev_refuse "$(basename -- "$0")" ;;
esac
dev_main=$(dirname "$(git -C "$(dirname "${BASH_SOURCE[0]}")" rev-parse --path-format=absolute --git-common-dir)")
# The command line of a lane.py that is sending a lane to its gate, for pgrep -f: the Python that runs it, by a path within the main checkout (its worktrees
# lie there, one with a space in its name too, but no other .py comes first) or a relative one; not a shell or an agent whose text names it, nor a self-test's copy in a temporary folder.
dev_shipping="^([^ ]*/)?[Pp]ython[0-9.]*( -[A-Za-z]+)* ($(sed 's/[][\.*^$+?(){}|]/\\&/g' <<<"$dev_main")/(([^.]|[.][^p])*/)?|([^/ ][^ ]*/)?)lane\\.py (ship|batch|batch-drop|plan --go)( |\$)"
dev_state=${RS_DEV_STATE:-$HOME/.claude/projects/$(tr /. -- <<<"$dev_main")/handoff}
dev_repo=${GITHUB_REPOSITORY:-$(git -C "$dev_main" remote get-url origin 2>/dev/null | sed -E 's#\.git$##; s#^.*[:/]([^/]+/[^/]+)$#\1#' || true)}
dev_hosts=${RS_DEV_HOSTS:-$HOME/.config/rock-solid/dev-hosts}
mkdir -p "$dev_state/runs"
dev_who() {
	local b
	if [ -z "$dev_cloud" ]; then basename "$(git rev-parse --show-toplevel)"; return; fi
	# Two machines may stand on one commit with no branch: this one's name is random, of no use to anyone else.
	[ -s "$dev_state/machine-name" ] || od -An -N4 -tx4 /dev/urandom | tr -d ' ' >"$dev_state/machine-name"
	b=$(git symbolic-ref --short -q HEAD || echo "cloud-$(git rev-parse --short HEAD)-$(cat "$dev_state/machine-name")")
	tr -c 'A-Za-z0-9._\n-' - <<<"$b"
}
dev_keep_log() {
	[ -n "$dev_cloud" ] || return 0
	mkdir -p "$dev_state/runs/logs"
	find "$dev_state/runs/logs" -type f -mtime +7 -delete
	dev_log=$dev_state/runs/logs/$(date +%m%d-%H%M%S)-$1-$$.log
	exec > >(tee -a "$dev_log") 2> >(tee -a "$dev_log" >&2)
	echo "$(basename "$0" .sh): log kept in $dev_log" >&2
}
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
dev_list=${RS_DEV_MACHINES:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/machines}
if [ -n "$dev_cloud" ]; then
	# The ledger has this name on the Mac too, for the scripts outside this folder.
	# The main checkout stays when a worktree goes, but may be of a commit that has no cloud-res.py.
	[ -x ~/.claude/bin/res ] || {
		dev_res=$dev_main/scripts/dev/cloud-res.py
		[ -x "$dev_res" ] || dev_res=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/cloud-res.py
		mkdir -p ~/.claude/bin && ln -sfn "$dev_res" ~/.claude/bin/res
	}
	if [ -z "${RS_DEV_MACHINES:-}" ]; then
		dev_list=$dev_state/machines
		dev_new=$(mktemp "$dev_list.XXXXXX")
		~/.claude/bin/res ls | sed -nE '1s/^capacity ([0-9]+) cpu ([0-9]+) GB.*/cloud self \1 \2 - -/p' >"$dev_new" && mv "$dev_new" "$dev_list"
	fi
fi
dev_machines() {
	local n reach _
	while read -r n reach _; do
		case $n in '' | '#'*) continue ;; esac
		case " ${*:-$reach} " in *" $reach "*) echo "$n" ;; esac
	done <"$dev_list"
}
dev_machine() {
	local n reach cpu gb runners fleet ssh
	# shellcheck disable=SC2034 # each is read by its name, ${!2}
	while read -r n reach cpu gb runners fleet ssh; do
		[ "$n" != "$1" ] || { echo "${!2}"; return; }
	done <"$dev_list"
}
dev_ssh_to() {
	local s
	case $(dev_machine "$1" reach) in vm) s="ssh -F $HOME/.lima/$1/ssh.config" ;; lent | server) s=$(dev_ssh) ;; *) return 0 ;; esac
	echo "$s $(dev_machine "$1" ssh)"
}
dev_host() { case $(dev_machine "$1" reach) in vm) echo "lima-$1" ;; lent | server) dev_conf "$1" ;; esac; }
dev_room() {
	echo 't=0 m=0'
	case $1 in
	# Each soak run, --forever's or a one-off under another base, has one control-plane voter.
	box) cat <<-'E' ;;
		s=$(ps -C rock-solid -o args= | grep -c ' ctl .*/run[.][0-9-]*/recorder-1'); t=$((t + s)) m=$((m + 2 * s))
		pgrep -f 'scripts/posix[.]sh' >/dev/null && t=$((t + 1)) m=$((m + 2))
		pgrep -f 'actions-runner/bin/Runner[.]Worker' >/dev/null && t=$((t + 4)) m=$((m + 10))
		pgrep -f 'actions-runner-gate/bin/Runner[.]Worker' >/dev/null && t=$((t + 2)) m=$((m + 4))
	E
	# The kernel tests time a mount's answers, and somebody may have started them by hand, or one of their programs alone, which gets RS_FUSE_DIR: nothing
	# beside them, nor they beside another. The brackets keep the pattern from finding the shell that asks.
	rs-test) echo "! { pgrep -x fuse-review.sh || pgrep -f 'RS_FUSE_DI[R]='; } >/dev/null || t=$(dev_machine rs-test cpu) m=$(dev_machine rs-test gb)" ;;
	# Its runners' jobs come at any time and book no memory here, so theirs counts always (MemoryMax 7 GiB each).
	rs-ci) echo 'j=$(pgrep -cx Runner.Worker); t=$((t + 4 * j)) m=12' ;;
	esac
	cat <<-E
		export RES_CPU=\$(($(dev_machine "$1" cpu) - t)) RES_MEM_GB=\$(($(dev_machine "$1" gb) - m))
		room() { echo "\$(~/runs/res ls | head -1) (after \$t cpu \$m GB for jobs outside its ledger)"; }
	E
}
dev_fleet() {
	local n f how
	for n in $(dev_machines); do
		f=$(dev_machine "$n" fleet) how=local
		[ "$f" != - ] || continue
		[ "$(dev_machine "$n" reach)" = self ] || { [ -n "$(dev_host "$n")" ] || continue; how="$(dev_ssh_to "$n") $(dev_host "$n")"; }
		echo "$n $(dev_machine "$n" cpu) $(dev_machine "$n" gb) ${f%%:*} ${f#*:} $how"
	done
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
dev_github() {
	# On the Mac preempt-loop.sh writes the file; here the scripts that read it do, one a minute between them.
	[ -z "$dev_cloud" ] || python3 "$(dirname "${BASH_SOURCE[0]}")/poll.py" || return 1
	jq -e --argjson now "$(date +%s)" '$now - .at <= 180' "$dev_state/runs/github.json" >/dev/null 2>&1 && jq "$@" "$dev_state/runs/github.json"
}
dev_ago() {
	local t=$(($(date +%s) - $1))
	date -u -r $t +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d @$t +%Y-%m-%dT%H:%M:%SZ
}
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	case ${1:-} in fleet) dev_fleet; exit ;; room) dev_room "$2"; exit ;; esac
	printf '%s\n' "main=$dev_main" "shipping=$dev_shipping" "state=$dev_state" "repo=$dev_repo" "cloud=$dev_cloud" "hosts=$dev_hosts" "key=$(dev_conf key)" "ssh=$(dev_ssh)"
	while read -r n reach cpu gb runners _; do
		case $n in '' | '#'*) continue ;; esac
		h=$(dev_host "$n")
		echo "machine.$n=$reach $cpu $gb $runners${h:+ $(dev_ssh_to "$n") $h}"
	done <"$dev_list"
fi
