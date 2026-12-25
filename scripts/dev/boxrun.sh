#!/bin/bash
# boxrun.sh <command...>: runs a heavy command (a package run, seeds.sh, TLC ci) on a Linux runner at the
# current worktree's committed HEAD, instead of on the Mac. Run it from your worktree. Uncommitted changes are
# NOT sent: commit (WIP is fine) first. Output streams back; the exit code is kept.
#   scripts/dev/boxrun.sh scripts/seeds.sh TestFoo TestBar
#   scripts/dev/boxrun.sh go test -p 1 -count=1 ./internal/chunkstore
# A go test -run fails when any package it names reports "no tests to run": name only the packages that hold the tests.
# A run books BOXRUN_CPU cpu (default: a leading JOBS= or WORKERS= of the command, else 3 for go test, which fits
# the box beside a conform job and the soak, else 4) and BOXRUN_MEM GB
# (default cpu + 2), and runs with GOMAXPROCS, WORKERS and JOBS of its cpu, GOMEMLIMIT and HEAP of its GB less 2.
# conform.sh, conform-part.sh, specmut.sh and mutate-part.sh give HEAP to each of JOBS TLCs at once: they get that HEAP divided by JOBS, and book
# 2 GB a TLC plus 2 unless BOXRUN_MEM or a HEAP= in the command says otherwise.
# seeds.sh and go test (gate-test.sh's too) book by process instead: seeds.sh runs JOBS test processes at once and go test up to -p (TEST_P),
# one a package it names, each booking its recorded peak RSS plus 15% (at least 0.5 GB, 2 GB when unknown) as its GOMEMLIMIT, and the run 1 GB more; on each
# runner JOBS and -p are cut to what fits its memory, and seeds.sh books one cpu per process. Peaks are kept per
# seeded test, or package with its -run filter, in runs/mem-peak.tsv (the run's largest process, from GNU time: in a run
# of several, a new high counts for the one with the largest record, never for the others);
# a run its scope stopped for memory prints "OOM at N GB" and records a quarter more than it booked.
# BOXRUN_WAIT=SECONDS gives up, exit 75, when no runner had room for that long; without it a run waits as long as it takes.
# BOXRUN_DRY=1 prints each runner's booking and whether its ledger admits it now, and runs nothing.
# A runner admits runs while they fit beside what runs there, in its own ledger (~/runs/res, a copy of the
# Mac's res). The runners, their caps and their order are the list in the file machines; what is particular to one:
# the Mac's Lima VM rs-ci (rs-ci.sh; arm64) keeps 4 cpu for each of its two GitHub runners while busy and 12 GB always, so a run
# has 6 GB at most, and 12 in all while no job or gate wants them; boxrun starts it when it is down and waits for up to 2 minutes
# before hosted. The Lima VM rs-test is tried while it is up (arm64, no java, so no TLC). A run that fits either books its cpu in
# the Mac's ledger too, seeds.sh with fewer processes and TLC with fewer workers when less is free there. A models.sh ci run of 10 minutes or more by
# scripts/model-times.tsv tries the Mac and its VM last, once hosted refused it too. On a lent machine that is the night sweep's runner
# (lap) a sweep job is cancelled for the run; lap2 is Linux in Windows. The box (SYS-2, amd64) gives 8 of work.slice's 10
# threads, less the soak, the posix suites and the jobs of its GitHub runners. Runs at once on one runner have worktrees of their own.
# BOXRUN_RUNNER names the runners to try, in order, every 10 s (default: the list's, then "hosted local", with each
# lent machine only if it answers as the run starts); mac is rs-ci. On a cloud machine they are local, that machine itself (Linux, its whole
# cpu, by its ledger), and, once it had no room for 30 s, hosted; no other is in reach. A runner that does not answer is not tried again in that call. A
# run has a result only by its last line, which the machine prints with the command's own exit code, whatever ssh says; without it
# boxrun stops the run there if it can reach it, records it as lost and places it again, twice at most (then exit 255). hosted: when no runner admitted the run within 30 s and GitHub's hosted runners have a slot free
# (ci-supply.py --hosted; a gate's queued jobs and older tryruns come first, the seed sweep yields), the run goes there as one
# try job (4 cpu / 16 GB, amd64), and prints the command's output when it ends; one that preempt.py cancels for a gate is
# placed again on the other runners, never hosted again in that call. local: once hosted has no slot either,
# the Mac itself, in a worktree of its own, when its ledger (res) admits the run (macOS: Linux-only tests skip). A
# runner that refuses prints why (its ledger, other tenants, a GitHub job, the heavy lock, hosted's queue) at first and every 5 minutes.
# The Mac's ledger keeps the place in line of a waiting boxrun whose booking it refused itself, as one entry named after the first such
# booking, often "in rs-ci", which is no run tied to rs-ci. Each start goes to
# runs/run-queue.tsv, each end to runs/boxrun-results.tsv (when, commit, runner, worktree, command, pass, fail
# or lost, seconds run), a hosted pass only with the line its job prints after the command, so an agent's own runs count as evidence. The body is one block, read whole before it runs, so an edit never reaches a run.
{
set -euo pipefail
case ${1:-} in -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
tag="$$-$(date +%s)"
here=$(dirname "$0")
. "$here/env.sh"
[ -n "${BOXRUN_DRY:-}" ] || dev_keep_log boxrun
cur='' started='' pidf='' began='' ended='' lost=0
# A failed or lost run's output is kept in runs/failed/, named in its result line, so its cause outlives the caller's terminal.
mkdir -p "$dev_state/runs/failed"
runout=$(mktemp "$dev_state/runs/failed/.run.XXXXXX")
sshlog=$runout.ssh
trap 'rm -f "$runout" "$sshlog" "$runout".said "$runout".rc "$runout".push' EXIT
exec > >(tee -a "$runout") 2> >(tee -a "$runout" >&2)
# The remote side runs in the session sshd made for it, so a dropped ssh does not stop it: remote_stop
# <runner> kills that session's process group by the pid it wrote, one file per attempt, and removes its
# worktree; exit 3 when the attempt wrote none (it never started), 255 when the runner can't be reached.
remote_stop() {
	$(sshcmd "$1") -o ConnectTimeout=10 "$(dev_host "$1")" \
		"f=$pidf; [ -s \$f ] || exit 3; kill -TERM -\$(cat \$f) 2>/dev/null || sudo -n kill -TERM -\$(cat \$f); rm -f \$f
sleep 2; cd ~/rock-solid && { flock 9; git worktree remove --force $wt 2>/dev/null; } 9>~/runs/.boxrun-wt.lock; true" </dev/null
}
stop() {
	echo "boxrun: interrupted" >&2
	case $cur in
	'') ;;
	hosted) ghrun_cancel "$id" try "$branch" "boxrun interrupted" >/dev/null || true; rm -f "$dev_state/runs/preempt-held/$id" ;;
	local) kill -TERM "$lpid" 2>/dev/null; sleep 2; git worktree remove --force "$lwt" 2>/dev/null || true ;;
	*) remote_stop "$cur" || true ;;
	esac
	[ -z "$started" ] || qlog hosted "$started"
	exit 130
}
trap stop INT TERM HUP
[ $# -gt 0 ] || { echo "usage: $0 <command...>" >&2; exit 2; }
case $1 in [A-Za-z_]*=*) set -- env "$@" ;; esac
. "$here/ghrun.sh"
ghrun_no_deep "$@"
git diff --quiet HEAD -- || echo "boxrun: warning: uncommitted changes are not sent; running $(git rev-parse --short HEAD)" >&2
sha=$(git rev-parse HEAD)
wt="\$HOME/runs/boxrun-${sha:0:12}-$tag"
args="$*"
argv=("$@")
top=$(git rev-parse --show-toplevel)
who=$(dev_who)
name=$(printf %q "rock-solid boxrun $who: ${*:1:6}")
cpu0=4
case " $* " in *" go test "* | *" scripts/gate-test.sh "*) cpu0=3 ;; esac
for a in "$@"; do
	case $a in JOBS=[0-9]* | WORKERS=[0-9]*) cpu0=${a#*=} ;; env) ;; *=*) ;; *) break ;; esac
done
cpu0=${BOXRUN_CPU:-$cpu0}
peaks="$dev_state/runs/mem-peak.tsv"
kind='' procs='' askp='' keys=() run='' prev=''
for a in "$@"; do
	case $kind in
	'') case $a in *gate-test.sh) kind=gatetest procs=${procs:-3} ;; TEST_P=[0-9]* | JOBS=[0-9]*) procs=${a#*=} procs=${procs%% *} ;; *seeds.sh) kind=seeds ;; test) [ "$prev" != go ] || kind=gotest ;; esac ;;
	seeds) case $a in Test*) keys+=("$a") ;; esac ;;
	gatetest) keys+=("$a") ;;
	gotest)
		case $prev in -run) run=$a ;; -p) procs=$a ;; esac
		case $a in -run=*) run=${a#-run=} ;; -p=*) procs=${a#-p=} ;; -*) ;; . | ./* | */*) [ "$prev" = -run ] || keys+=("$a") ;; esac ;;
	esac
	prev=$a
done
case $kind in
seeds) [ ${#keys[@]} -gt 0 ] || keys=(seeds.sh); procs=${procs:-$cpu0} ;;
gatetest)
	case " ${keys[*]-} " in "  " | *...* | *" rest "*) ;; *) ((procs <= ${#keys[@]})) || procs=${#keys[@]} ;; esac
	[ ${#keys[@]} -gt 0 ] || keys=(rest) ;;
gotest)
	[ ${#keys[@]} -gt 0 ] || keys=(.)
	askp=$procs procs=${procs:-$cpu0}
	case " ${keys[*]} " in *...*) ;; *) ((procs <= ${#keys[@]})) || procs=${#keys[@]} ;; esac
	[ -z "$run" ] || for i in "${!keys[@]}"; do keys[i]="${keys[i]} -run $run"; done ;;
esac
# per is the MB a process books: its key's latest recorded peak (the largest of the run's keys) plus 15%.
recorded() { awk -F'\t' -v k="$1" '$1 == k { v = $2 } END { print v + 0 }' "$peaks" 2>/dev/null || true; }
per=0
for k in ${kind:+"${keys[@]}"}; do
	v=$(recorded "$k")
	[ "${v:-0}" -gt 0 ] || v=1780
	((v <= per)) || per=$v
done
per=$((per * 115 / 100))
((per >= 512)) || per=512
start=$(date +%s)
# tlc: it runs the model checker. long: for 10 minutes or more by scripts/model-times.tsv, a configuration without a row counting as that.
tlc='' long=''
case "$args" in *models.sh* | *conform.sh* | *conform-part.sh*) tlc=1 ;; esac
case "$args" in *models.sh\ ci\ *)
	# shellcheck disable=SC2086 # a configuration's path has no space
	long=$(printf '%s\n' ${args#*models.sh ci } | sed 's|^models/||; s|/$||' | awk -F'\t' 'FILENAME == ARGV[1] { t[$1] = $2; if ($1 ~ /\/(ci|neg-)/) { sub(/\/.*/, "", $1); t[$1] += $2 }; next }
		{ s += $1 in t ? t[$1] : 600 } END { if (s >= 600) print 1 }' "$([ -f "$top/scripts/model-times.tsv" ] && echo "$top/scripts/model-times.tsv" || echo /dev/null)" -) || echo "boxrun: how long this runs could not be read: taken for short" >&2 ;;
esac

# jobs_each: each of JOBS TLCs takes a heap of its own; asked is the JOBS the command names, in a string too.
jobs_each='' asked=''
case "$args" in *conform.sh* | *conform-part.sh* | *specmut.sh* | *mutate-part.sh*) jobs_each=1 ;; esac
[[ ! $args =~ JOBS=([1-9][0-9]*) ]] || asked=${BASH_REMATCH[1]}

# mac_free: the cpu the Mac's ledger has free.
mac_free() { ~/.claude/bin/res ls 2>/dev/null | sed -nE '1s/.*free ([0-9]+).*/\1/p'; }

# book <runner> sets the run's cpu, mem, environment, command and booking line for that runner; it fails when
# not even one process fits there.
book() {
	local cap p=1 pj a prev='' out=()
	cpu=$cpu0
	mem=$((cpu + 2))
	[ -z "$jobs_each" ] || [[ $args == *HEAP=* ]] || mem=$((${asked:-$cpu} * 2 + 2))
	mem=${BOXRUN_MEM:-$mem}
	local gb=$((mem > 3 ? mem - 2 : 1)) lim
	lim=${gb}GiB
	booking="$cpu cpu $mem GB"
	if [ -n "$kind" ]; then
		cap=$(caps "$1"); cap=${BOXRUN_MEM:-${cap#* }}
		p=$(((cap * 1024 - 1024) / per))
		((p <= procs)) || p=$procs
		((p >= 1)) || return 1
		if [ "$kind" = seeds ] && [ -z "${BOXRUN_CPU:-}" ]; then
			# The Mac's free cpu, when less than the run wants, is taken rather than waited for; under half of it only after a
			# minute, when hosted had no slot either.
			case $1 in rs-* | local)
				cap=$(mac_free)
				((${cap:-0} < 1 || cap >= p || (cap * 2 < p && $(date +%s) - start < 60))) || p=$cap ;;
			esac
			cpu=$p
		fi
		mem=${BOXRUN_MEM:-$(((p * per + 2047) / 1024))}
		lim=${per}MiB
		booking="$cpu cpu $mem GB: $p of $procs processes at $(gbs $per) GB"
	fi
	# TLC takes what is free of the Mac's cpu too, but never under half of what it asks: its time limits allow for no more.
	case $1:$tlc:${BOXRUN_CPU:-} in rs-*:1: | local:1:)
		cap=$(mac_free)
		((${cap:-0} >= cpu || ${cap:-0} * 2 < cpu)) || cpu=$cap booking="$cap cpu $mem GB" ;;
	esac
	# go test's -p caps its compiles too: the caller's stays when every package's process fits.
	pj=$p
	((p < procs)) || pj=${askp:-$p}
	for a in "${argv[@]}"; do
		case $kind:$prev:$a in
		*:*:*' '*) ;; # a script for bash -c, not a setting
		seeds:*:JOBS=[0-9]*) a=JOBS=$p ;;
		:*:WORKERS=[0-9]* | :*:JOBS=[0-9]*) ((${a#*=} <= cpu)) || a=${a%%=*}=$cpu ;;
		gatetest:*:TEST_P=[0-9]*) a=TEST_P=$((p < procs ? p : 3)) ;;
		gotest:-p:*) a=$pj ;;
		gotest:*:-p=*) a=-p=$pj ;;
		esac
		out+=("$a")
		[ "$kind:$prev:$a" != gotest:go:test ] || out+=(-p "$pj")
		prev=$a
	done
	set -- "${out[@]}"
	# go test passes when -run matches no test of a package; boxrun fails such a run.
	case " $* " in
	*" go test "*" -run"*)
		set -- bash -c 'set -o pipefail; env "$@" 2>&1 | awk "/no tests to run/ { n = 1 } { print; fflush() } END { if (n) print \"boxrun: a package has no test the -run filter names\"; exit n }"' boxrun "$@" ;;
	esac
	cmd=$(printf '%q ' "$@")
	[ -n "$kind" ] || p=$cpu
	p_run=$p
	local heap=${gb}g
	[ -z "$jobs_each" ] || heap=$((gb * 1024 / ${asked:-$p}))m
	runenv="GOMEMLIMIT=\${GOMEMLIMIT:-$lim} GOMAXPROCS=\${GOMAXPROCS:-$cpu} WORKERS=\${WORKERS:-$cpu} JOBS=\${JOBS:-$p} HEAP=\${HEAP:-$heap}"
	[ "$kind" != gatetest ] || runenv+=" TEST_P=$((p < procs ? p : 3)) TEST_PARALLEL=$cpu"
}

# again counts a run with no result; it fails at the third, as the command itself may be what ends the connection.
again() {
	lost=$((lost + 1))
	((lost < 3)) || { echo "boxrun: no result $lost times: given up" >&2; return 1; }
	echo "boxrun: placing the run again" >&2
}

gbs() { echo "$(($1 / 1024)).$(($1 % 1024 * 10 / 1024))"; }

# caps <runner>: the cpu and GB its runs share, less what always runs there.
caps() {
	case $1 in
	local) [ -z "$dev_cloud" ] || { echo "$(dev_machine cloud cpu) $(dev_machine cloud gb)"; return; }
		echo $(($(getconf _NPROCESSORS_ONLN) - 2)) $(($(sysctl -n hw.memsize 2>/dev/null || awk '$1 == "MemTotal:" { print $2 * 1024 }' /proc/meminfo) / 1073741824 - 12)) ;;
	hosted) echo 4 16 ;;
	rs-ci) echo "$(dev_machine rs-ci cpu) $(($(dev_machine rs-ci gb) - 12))" ;;
	*) echo "$(dev_machine "$1" cpu) $(dev_machine "$1" gb)" ;;
	esac
}

# qlog <runner> <started>: one line per run that started, for ci-supply.py's queue summary. A run on a
# runner is logged when it ends, as boxrun learns only then that the runner admitted it.
qlog() {
	local f="$dev_state/runs/run-queue.tsv"
	[ -s "$f" ] || printf 'asked\tstarted\twaited\trunner\tcpu\tmem\tworktree\tcommand\n' >"$f"
	printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$start" "$2" $(($2 - start)) "$1" "$cpu" "$mem" "$who" "$args" >>"$f"
}

# result <runner> <started> <rc> [lost]: one line per run that ended, its outcome by exit code, or lost.
result() {
	local f="$dev_state/runs/boxrun-results.tsv" o=${4:-fail}
	[ -s "$f" ] || printf 'ended\tsha\trunner\tworktree\tcommand\tresult\tseconds\n' >"$f"
	[ "$3" != 0 ] || o=pass
	printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$(date +%s)" "$sha" "$1" "$who" "$args" "$o" $(($(date +%s) - $2)) >>"$f"
	[ $o = pass ] || { local k; k="$dev_state/runs/failed/$(date +%m%d-%H%M%S)-${sha:0:8}-$1.log"; cp "$runout" "$k"; echo "boxrun: output kept in $k" >&2; }
}

# sshcmd <runner> [own]: the ssh to it. The short questions of every boxrun share one connection a runner, as sshd drops new ones at
# random once ten are being opened; a run has its own, so no other's end takes it along.
sshcmd() {
	local o="-o BatchMode=yes -o ServerAliveInterval=60 -o ControlPath=none"
	[ -n "${2:-}" ] || o="-o BatchMode=yes -o ServerAliveInterval=15 -o ControlMaster=auto -o ControlPersist=120 -o ControlPath=~/.ssh/boxrun-%C"
	echo "$(dev_ssh_to "$1") $o"
}
runners() {
	if [ -n "$dev_cloud" ]; then echo "${BOXRUN_RUNNER:-local hosted}"; return; fi
	if [ -n "${BOXRUN_RUNNER:-}" ]; then echo "${BOXRUN_RUNNER//mac/rs-ci}"; return; fi
	local n
	for n in $(dev_machines vm lent server); do
		# rs-test has no java, so TLC runs (models.sh, conform.sh) skip it.
		case $n in rs-test) case "$args" in *models.sh* | *conform.sh* | *conform-part.sh* | *tlc*) continue ;; esac
			[ "$(limactl list --format '{{.Status}}' rs-test 2>/dev/null)" = Running ] || continue ;; esac
		case $n:$long:${spill:-} in rs-ci:1:) continue ;; esac
		case $(dev_machine "$n" reach):" $laps " in lent:*" $n "*) ;; lent:*) continue ;; esac
		echo "$n"
	done
	echo hosted local
}

# prepare pushes the commit, origin/main for lint's model gate, and the ledger to the runner, and clears
# worktrees a killed run left.
# pushc: pushes to one host take turns there, as runs started together pushing one sha race in receive-pack
# ("reference already exists", "unable to migrate objects to permanent storage"); it retries a dropped push,
# and one to a machine that seems away only when the run may go nowhere else.
pushc() {
	local try
	for try in 1 2 3; do
		GIT_SSH_COMMAND="$(sshcmd "$1")" git push -q --receive-pack='flock ~/.boxrun-push.lock git-receive-pack' "$(dev_host "$1"):rock-solid" "+$sha:refs/boxrun/$sha" "+refs/remotes/origin/main:refs/remotes/origin/main" 2>"$runout.push" && return 0
		cat "$runout.push" >&2
		! grep -qE 'connect to host|Could not resolve hostname' "$runout.push" || [ "$(runners | xargs)" = "$1" ] || return 1
		sleep $((try * 3))
	done
	return 1
}
prepare() {
	if [ "$1" = rs-ci ] && ! { [ -e ~/.cache/rock-solid/rs-ci.ready ] && pgrep -qf 'limactl hostagent .*[ /]rs-ci$'; }; then
		[ -n "$vmup" ] || { vmup=$(($(date +%s) + 120)); echo "boxrun: starting rs-ci" >&2; "$here/rs-ci.sh" up >/dev/null 2>&1 & }
		return 75
	fi
	pushc "$1" &&
		$(sshcmd "$1") "$(dev_host "$1")" "set -e; mkdir -p ~/runs; cat >~/runs/res.$tag
# A connection that dies here leaves a part of it, or nothing, and bash runs an empty file as a success.
[ \"\$(cksum <~/runs/res.$tag)\" = '$(cksum <~/.claude/bin/res)' ] || { rm -f ~/runs/res.$tag; echo \"boxrun: the ledger's program did not arrive whole on $1\" >&2; exit 75; }
chmod +x ~/runs/res.$tag; mv ~/runs/res.$tag ~/runs/res
cd ~/rock-solid
# Worktree adds and removals of concurrent runs share one lock.
exec 9>~/runs/.boxrun-wt.lock; flock 9
for old in \$(find ~/runs -maxdepth 1 -name 'boxrun-*' ! -name '*.pid*' -mtime +0); do git worktree remove --force \$old || true; done
$( [ "$1" = rs-test ] || [ "$1" = rs-ci ] && echo "find ~/tmp -mindepth 1 -maxdepth 1 -mmin +360 -exec rm -rf {} + 2>/dev/null || true
find ~/soak -maxdepth 1 -name 'kept.*' -mtime +1 -exec rm -rf {} + 2>/dev/null || true
[ \$(df --output=pcent ~ | tail -1 | tr -dc 0-9) -lt 75 ] || (. ~/.profile; go clean -cache) || true" )
[ \$(df -Pk ~ | awk 'NR == 2 { print \$4 }') -ge 10485760 ] || { echo \"boxrun: \$(hostname) has under 10 GB free\" >&2; exit 75; }" <~/.claude/bin/res
}

# attempt <runner> <waited s> <command...> runs the command if it fits on the runner now, else exits 75 at once.
attempt() {
	local r=$1 waited=$2 res=() room room_mac lock="\$HOME/.cache/rock-solid/heavy.lock" wait=''
	shift 2
	[ "$r" != local ] || { local_run "$waited"; return; }
	room=$(dev_room "$r")
	case $r,$(dev_machine "$r" runners) in
	box,*)
		# Old boxrun.sh runs take boxrun.lock alone; the soak holds the heavy lock for good.
		# 8 of the slice's 10 threads: its 12 are 6 cores, and conform's slowest trace beside runs is near its limit (testing-clusters.md).
		lock="\$HOME/.cache/rock-solid/boxrun.lock" ;;
	*,night=*)
		# The laptop's night sweep job waits while an agent's run holds the heavy lock (sweep-night.yml), and a run here for that job
		# to end, whichever of the two came first: so once the run fits, the job is cancelled, below, even while it only waits.
		wait='t=0; while pgrep -x Runner.Worker >/dev/null; do [ $t -lt 120 ] || { echo "boxrun: the night sweep job did not end" >&2; exit 75; }; sleep 5; t=$((t + 5)); done; ' ;;
	rs-test,*)
		# rs-test.sh books the VM's memory in the Mac's ledger; one started by hand has booked none, so the run books its own.
		~/.claude/bin/res ls 2>/dev/null | grep -F 'lima rs-test' >/dev/null && room_mac=1 || room_mac=$mem
		res=(~/.claude/bin/res run --now --cpu "$cpu" --mem "$room_mac" --name "rock-solid boxrun in rs-test: ${*:1:6}" --) ;;
	rs-ci,*)
		# Its memory is booked in the Mac's ledger while it runs (rs-ci.sh), and its runners' jobs book their cpu there.
		res=(~/.claude/bin/res run --now --cpu "$cpu" --mem 0 --name "rock-solid boxrun in rs-ci: ${*:1:6}" --) ;;
	esac
	# $wt is this process's own: a retry on the same runner after a killed attempt (preempted for a gate) finds
	# that attempt's worktree, so it is removed before the add.
	# Every run holds the heavy lock shared: old boxrun.sh runs, which take it alone, and the laptop's
	# night sweep see it. Its scope's cgroup and GNU time's peak go beside the pid file, for peak.
	local job="env CAPPED_MEM=${mem}G ~/runs/capped flock -n -s -E 75 $lock sh -c 'cd ~/rock-solid && { flock 9; git worktree remove --force $wt 2>/dev/null; git worktree add -q --detach $wt $sha; } 9>~/runs/.boxrun-wt.lock || exit 1
cut -d: -f3 /proc/self/cgroup >$pidf.cg
cd $wt
${wait}echo \"boxrun: $r (\$(hostname)) at \$(git rev-parse --short HEAD), waited $waited s, $booking\" >&2
[ ! -x /usr/bin/time ] || set -- /usr/bin/time -f %M -o $pidf.peak \"\$@\"
env $runenv CI_LIMIT=\${CI_LIMIT:-1500} \"\$@\"; rc=\$?
cd ~/rock-solid && { flock 9; git worktree remove --force $wt; } 9>~/runs/.boxrun-wt.lock
exit \$rc' sh $cmd"
	[ -z "${BOXRUN_DRY:-}" ] || job=true
	# ssh's own messages go to $sshlog, so a failure to connect, when the run never started, is told from the run's output.
	: >"$sshlog"
	local rc=0
	# in_ledger <job> [what runs it on the Mac] runs the job on the runner if its ledger admits it, and sets rc, began, by the line a run starts
	# with, and ended, by the last line, which holds the exit code. ssh can give 0 for a connection that died, so with no last line rc is 255.
	in_ledger() {
		local job=$1 pid='' own='' said=$runout.said
		shift
		[ "$job" = true ] || { pid="echo \$\$ >$pidf; " own=own; }
		: >"$said"
		# shellcheck disable=SC2046 # sshcmd prints a command and its options
		{ {
			rc=0
			"$@" $(sshcmd "$r" $own) -E "$sshlog" "$(dev_host "$r")" "set -e; . ~/.profile; set +e
${pid}find ~/runs -maxdepth 1 -name 'boxrun-*.pid*' -mmin +1440 -delete 2>/dev/null
$room
BOXRUN=1 ~/runs/res run --now --cpu $cpu --mem $mem --name $name -- $job; rc=\$?
[ \$rc != 75 ] || [ -z '$why' ] || echo \"boxrun: $r has no room for $cpu cpu $mem GB: \$(room)\$(w=\$(~/runs/res ls | grep -c '^  waiting'); [ \$w = 0 ] || echo \", \$w older runs waiting\")\$(pgrep -x Runner.Worker >/dev/null && echo ', a GitHub job runs')\$(flock -n -s $lock true || echo ', the heavy lock is held alone')\" >&2
[ \$rc != 75 ] || rm -f $pidf*
echo \"boxrun-end $tag \$rc\" >&2
exit \$rc" </dev/null 2>&1 1>&3 || rc=$?
			echo $rc >"$runout.rc"
		} | LC_ALL=C awk -v end="boxrun-end $tag " -v start="boxrun: $r (" -v said="$said" '
			i = index($0, end) { print "ended " substr($0, i + length(end)) >said; if (i > 1) print substr($0, 1, i - 1); fflush(); next }
			index($0, start) == 1 && / at / { print "began" >said }
			{ print; fflush() }' >&2; } 3>&1 &
		# bash runs a trap only between foreground commands; waiting on a background ssh lets an interrupt in at once.
		wait $! || true
		rc=$(cat "$runout.rc")
		began=$(sed -n '/^began$/p' "$said") ended=$(sed -n 's/^ended \([0-9][0-9]*\)$/\1/p' "$said")
		# With no last line, only a refusal by the Mac's ledger, which never asked the runner, is an answer.
		if [ -n "$ended" ]; then rc=$ended; elif [ $rc != 75 ] || [ $# = 0 ]; then rc=255; fi
	}
	# The runner is asked first whether the run fits it, and the Mac's ledger only then: the Mac's refusal keeps the run a place in the
	# Mac's line, which others wait behind, and a run that waits for the VM's memory takes none.
	in_ledger true
	# One idle GitHub runner's 6 GB are lent to a run; the entry's name tells mac-runners.sh to offer gates one runner fewer meanwhile.
	if [ "$r:$rc" = rs-ci:75 ] && macs_idle; then
		rc=0 room=${room/m=12/m=6}
		res=("${res[@]/boxrun in rs-ci:/boxrun in rs-ci (lent):}")
		in_ledger true
	fi
	if [ $rc = 0 ] && [ -n "$wait" ] && [ -z "${BOXRUN_DRY:-}" ] && $(sshcmd "$r") "$(dev_host "$r")" "pgrep -x Runner.Worker >/dev/null" </dev/null; then
		echo "boxrun: cancelling the laptop's night sweep" >&2
		for id in $(dev_github -r '.runs[] | select((.path | endswith("/sweep-night.yml")) and .status != "completed") | .id'); do
			ghrun_cancel "$id" sweep-night main "boxrun takes the laptop" || true
		done
	fi
	if [ $rc = 0 ]; then in_ledger "$job" ${res[@]+"${res[@]}"}; else res=(); fi
	[ ! -s "$sshlog" ] || cat "$sshlog" >&2
	[ $rc != 75 ] || [ -z "$why" ] || [ ${#res[@]} = 0 ] || echo "boxrun: $r books its $cpu cpu on the Mac too: $(~/.claude/bin/res ls | head -1)" >&2
	return $rc
}

# macs_idle says whether no job for the Mac's GitHub runners is queued, under way or about to be planned.
macs_idle() {
	! pgrep -f 'lane\.py (ship|batch|batch-drop|plan --go)( |$)' >/dev/null && dev_github -e '.jobs as $j | [.runs[] | select(.status != "completed")
		| {gate: (.path | endswith("/gate.yml")), jobs: [$j["\(.id)"] // [] | .[] | select(.status != "completed")], planned: any($j["\(.id)"] // [] | .[]; .name == "plan" and .status == "completed")}]
		| all(.[]; all(.jobs[]; .labels | index("rs-mac") | not) and ((.gate | not) or .planned))' >/dev/null
}

# local_run <waited s> runs the command on the Mac itself, in a worktree of its own, if the Mac's ledger admits it
# now, else returns 75: the last resort, tried once the hosted runners are full too. A Linux-only test skips there.
lwt="$HOME/.cache/rock-solid/boxrun/$tag" lpid=
local_run() {
	local job rc=0
	job="git worktree add -q --detach $lwt $sha && cd $lwt && echo \"boxrun: local (\$(hostname -s)) at ${sha:0:8}, waited $1 s, $booking\" >&2 && exec env $runenv CI_LIMIT=\${CI_LIMIT:-$([ -n "$dev_cloud" ] && echo 2000 || echo 1500)} $cmd"
	[ -z "${BOXRUN_DRY:-}" ] || job=true
	~/.claude/bin/res run --now --cpu "$cpu" --mem "$mem" --name "rock-solid boxrun local $who: ${args:0:60}" -- bash -c "$job" &
	lpid=$!
	wait $lpid || rc=$?
	git worktree remove --force "$lwt" 2>/dev/null || true
	[ $rc != 75 ] || [ -z "$why" ] || echo "boxrun: local has no room for $cpu cpu $mem GB: $(~/.claude/bin/res ls | head -1)" >&2
	return $rc
}

# hosted runs the command as one try job on GitHub's hosted runners when ghrun_hosted gives it a slot (a gate's jobs and
# older tryruns come first), else returns 75.
hosted() {
	git cat-file -e HEAD:.github/workflows/try.yml 2>/dev/null || return 75
	ghrun_hosted 1 "$start" || { [ -z "$why" ] || echo "boxrun: $refused" >&2; return 75; }
	# ghrun_branch takes HEAD, which may have moved since the call: the run is the call's commit.
	local asked=$sha suffix=$tag n
	# A cloud session cannot delete the branch, so it takes the first of three names none of its runs holds.
	if [ -n "$dev_cloud" ] && command -v flock >/dev/null; then
		for n in 1 2 3; do
			exec 8>"$dev_state/runs/box-name-$n"
			! flock -n 8 || { suffix=$n; break; }
		done
	fi
	ghrun_branch "try/$who-box-$suffix"
	sha=$asked
	ghrun_push
	ghrun_dispatch try.yml -f command="env CI_LIMIT=\${CI_LIMIT:-2000} $cmd" -f parts="[0]"
	cur=hosted
	echo "boxrun: dispatched to hosted, run $id at ${sha:0:8}; output comes when it ends" >&2
	ghrun_started "$id"
	started=$(date +%s)
	echo "boxrun: hosted (run $id) at ${sha:0:8}, waited $((started - start)) s: https://github.com/$dev_repo/actions/runs/$id" >&2
	rc=0
	ghrun_wait "$id" give-up || rc=$?
	if [ $rc = 3 ]; then
		# Whoever takes the hold first owns the run: without it preempt.py drops the run; once preempt.py has taken it, it reruns it.
		if rm "$dev_state/runs/preempt-held/$id" 2>/dev/null; then
			echo "boxrun: preempt.py cancelled hosted run $id for a gate; placing it again, off hosted" >&2
			cur='' started='' preempted=1
			return 75
		fi
		ghrun_wait "$id"
	fi
	# GitHub may give the log of a run that just ended without its end.
	local log=$runout.said
	for _ in 1 2 3 4 5; do
		ghrun_ask run view "$id" --log >"$log" || true
		[ "$conclusion" = success ] && ! grep -q 'part 0 of 1 passed$' "$log" || break
		sleep 15
	done
	awk -F'\t' '$2 ~ /^Run (eval |[.]ci\/scripts\/try-part[.]sh "[$]COMMAND")/ { sub(/^[^\t]*\t[^\t]*\t[^ ]* /, ""); if (p) print; if (/^part [0-9]+ of [0-9]+: /) p = 1 }' "$log"
	qlog hosted "$started"
	case $conclusion in
	success)
		rc=0
		grep -q 'part 0 of 1 passed$' "$log" || {
			echo "boxrun: hosted run $id passed at GitHub, but its log has no line that the command did: its result is unknown" >&2
			result hosted "$started" 255 lost
			again || exit 255
			cur='' started='' preempted=1
			return 75
		} ;;
	failure) rc=1 ;;
	*) if ghrun_preempted "$id"; then
			echo "boxrun: hosted run $id was cancelled by another hand, as the Mac's preempt.py does for a gate" >&2
			result hosted "$started" 255 lost
			again || exit 255
			cur='' started='' preempted=1
			return 75
		fi
		rc=255; echo "boxrun: the hosted run ended ${conclusion:-unknown to GitHub}: the command's result is unknown" >&2 ;;
	esac
	result hosted "$started" $rc "$([ $rc != 255 ] || echo lost)"
	cur='' started=''
	exit $rc
}

# peak <runner> reads back GNU time's largest process of the run and, when its scope was stopped for memory,
# says so; it records the peak per key for the next run's booking.
peak() {
	local out kb oom limit mb k v top='' hi=0
	out=$($(sshcmd "$1") -o ConnectTimeout=10 "$(dev_host "$1")" "f=$pidf; kb=\$(tail -1 \$f.peak 2>/dev/null); u=\$(cat \$f.cg 2>/dev/null); u=\${u##*/}; rm -f \$f.peak \$f.cg
o=; case \$u in run-*.scope) for s in --user --system; do [ \"\$(systemctl \$s show -p Result --value \$u 2>/dev/null)\" = oom-kill ] && o=\"oom \$(systemctl \$s show -p MemoryMax --value \$u)\" && break; done ;; esac
echo \"\${kb:-0}\" \$o" </dev/null 2>/dev/null) || return 0
	read -r kb oom limit <<<"$out"
	case $kb in *[!0-9]* | '') kb=0 ;; esac
	mb=$((kb / 1024))
	if [ "$oom" = oom ]; then
		case $limit in '' | *[!0-9]*) limit=$((mem * 1024)) ;; *) limit=$((limit >> 20)) ;; esac
		mb=$((limit / p_run > per ? limit / p_run : per))
		mb=$((mb * 5 / 4))
		if [ -n "$kind" ]; then
			echo "boxrun: OOM at $(gbs $limit) GB on $1 (booked $booking), rebook: recorded $mb MB a process for the next run" >&2
		else
			echo "boxrun: OOM at $(gbs $limit) GB on $1 (booked $booking), rebook with a larger BOXRUN_MEM" >&2
		fi
	fi
	[ -n "$kind" ] && ((mb > 0)) || return 0
	[ -s "$peaks" ] || printf 'key\tpeak_mb\trunner\tat\n' >"$peaks"
	for k in "${keys[@]}"; do v=$(recorded "$k"); ((v <= hi)) || hi=$v top=$k; done
	for k in "${keys[@]}"; do
		v=$(recorded "$k")
		((v > 0 && v < mb)) && [ "$k" != "$top" ] && [ "$oom" != oom ] || v=$mb
		printf '%s\t%s\t%s\t%s\n' "$k" "$v" "$1" "$(date +%s)" >>"$peaks"
	done
}

if [ -n "$dev_cloud" ]; then
	for r in ${BOXRUN_RUNNER:-}; do
		case $r in local | hosted) ;; *) echo "boxrun: $r is not in a cloud session's reach: BOXRUN_RUNNER names local (this machine) and hosted" >&2; exit 2 ;; esac
	done
fi

# The laptops come and go, and a push to one while it is away fails only after three tries: one question tells.
laps=
for r in $(dev_machines lent); do
	[ -n "${BOXRUN_RUNNER:-}" ] || [ -z "$(dev_host "$r")" ] || ! $(sshcmd "$r") "$(dev_host "$r")" true </dev/null >/dev/null 2>&1 || laps="$laps $r"
done

down=" "
for r in $(runners); do
	case $(dev_machine "$r" reach) in lent | server) [ -n "$(dev_host "$r")" ] || { echo "boxrun: not trying $r: no '$r' line in $dev_hosts (scripts/dev/README.md)" >&2; down="$down$r "; } ;; esac
done

down0=$down

if [ -n "${BOXRUN_DRY:-}" ]; then
	spill=1
	pidf="\$HOME/runs/boxrun-$tag-dry.pid"
	for r in $(runners); do
		case $down in *" $r "*) continue ;; esac
		book "$r" || { echo "boxrun: dry $r: not one process of $per MB fits" >&2; continue; }
		why=1
		rc=0
		[ "$r" = hosted ] || attempt "$r" 0 || rc=$?
		case $r:$rc in hosted:*) s="if a slot is free" ;; *:0) s="fits now" ;; *:75) s="no room now" ;; *) s="unreachable" ;; esac
		echo "boxrun: dry $r: $booking, $s: $cmd" >&2
	done
	exit 0
fi

ready=" "
said='' later='' vmup='' spill=$dev_cloud why='' preempted=''
echo "boxrun: $args" >&2
hosted_at=$((start + ${BOXRUN_SPILL:-30})) why_at=$start BOXRUN_RETRY=${BOXRUN_RETRY:-300}
while :; do
	# A refusal says why on the first pass and every 5 minutes after, when a runner that did not answer is tried again:
	# a pregate's 20 pieces started at once crowd out each other's connections, and a VM can come up later.
	why=
	(($(date +%s) < why_at)) || { why=1 down=$down0; why_at=$(($(date +%s) + BOXRUN_RETRY)); }
	for r in $(runners); do
		[ "$r" != hosted ] || continue
		[ "$r" != local ] || [ -n "$spill" ] || continue
		case $down in *" $r "*) continue ;; esac
		book "$r" || { echo "boxrun: $r cannot hold one process of $per MB" >&2; down="$down$r "; continue; }
		case $r$ready in
		local* | *" $r "*) ;;
		*)
			case $down in *" $r "*) continue ;; esac
			rc=0
			prepare "$r" || rc=$?
			# 75: no room on its disk, or the ledger's program did not arrive, so it is tried again later.
			[ $rc = 0 ] || { [ $rc = 75 ] && later=1 || { echo "boxrun: $r unreachable" >&2; down="$down$r "; }; continue; }
			ready="$ready$r " ;;
		esac
		rc=0
		began='' ended=''; t0=$(date +%s); pidf="\$HOME/runs/boxrun-$tag-$t0.pid"; cur=$r; attempt "$r" $((t0 - start)) "$@" || rc=$?; cur=
		if [ $rc = 255 ] && [ -z "$ended" ] && [ "$r" != local ]; then
			if [ -z "$began" ] && grep -qE 'banner exchange|kex_exchange_identification|connect to host|Could not resolve hostname' "$sshlog"; then
				echo "boxrun: $r could not be reached; the run never started there" >&2; down="$down$r "; continue
			fi
			for _ in 1 2 3; do
				krc=0
				remote_stop "$r" || krc=$?
				[ $krc = 255 ] || break
				sleep 5
			done
			# The run's first act is to say where it runs.
			[ -n "$began" ] || krc=3
			case $krc in
			3) [ -n "$began" ] || { echo "boxrun: $r dropped the connection before the run started" >&2; down="$down$r "; continue; }
				echo "boxrun: lost the connection to $r: the run's result is unknown" >&2 ;;
			255) echo "boxrun: lost the connection to $r: the run's result is unknown, and it may still run there" >&2 ;;
			*) echo "boxrun: lost the connection to $r: the run's result is unknown; stopped it there" >&2 ;;
			esac
			qlog "$r" "$t0"
			result "$r" "$t0" 255 lost
			again || exit 255
			down="$down$r "
			continue
		fi
		{ [ $rc = 75 ] && [ -z "$began" ]; } || { [ "$r" = local ] || peak "$r"; qlog "$r" "$t0"; result "$r" "$t0" $rc; exit $rc; }
	done
	case " $(runners | xargs) " in
	*" hosted "*)
		[ "$ready" != " " ] || [ -n "$vmup" ] || [[ "$dev_cloud ${BOXRUN_RUNNER:-local}" == "1 "*local* ]] || hosted_at=0
		# After a loss there another machine is tried, if one was reached at all.
		if { [ -z "$preempted" ] || [ "$ready" = " " ]; } && (($(date +%s) >= hosted_at)); then
			# The Mac itself takes the run only once the VM had its 2 minutes to come up.
			{ book hosted && hosted "$@"; } || { [ -z "$preempted" ] && (($(date +%s) < ${vmup:-0})); } || spill=1
			hosted_at=$(($(date +%s) + ${BOXRUN_HOSTED_RETRY:-30}))
		fi ;;
	*" local "*) [ "$ready" != " " ] && (($(date +%s) < start + 30)) || spill=1 ;;
	*) [ "$ready$later" != " " ] || { echo "boxrun: no runner reachable" >&2; exit 255; } ;;
	esac
	[ -n "$said" ] || { r=${ready# }; r="${r:-none reached}${spill:+, then local}"
		[ -z "$dev_cloud" ] || r=$(runners)
		echo "boxrun: no runner has room ($r); waiting" >&2; said=1; }
	[ -z "${BOXRUN_WAIT:-}" ] || (($(date +%s) - start < BOXRUN_WAIT)) || { echo "boxrun: not run: no room for $BOXRUN_WAIT s on $(runners | xargs)" >&2; exit 75; }
	sleep 10
done
}
