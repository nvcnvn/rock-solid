#!/bin/bash
# Spec conformance: runs the simulator's conformance traces and has the TLC scripts/models.sh pins check each is a behavior
# of its model ("From spec to code" in docs/design/protocol-models.md): a trace named voters-* of models/voters/voters.tla,
# recall-* of models/recall/recall.tla, any other of models/epoch/epoch.tla. Not part of lint; the conform workflow runs it nightly, and the gate
# workflow for a change to a path in scripts/conform-paths.
#   scripts/conform.sh                  every trace of TestConform*, or of the test RUN names, seeded
#                                       ones over COUNT seeds from FIRST (default 0): by default 10 of
#                                       the epoch model's, 50 of the voter model's,
#                                       10 of each of the recall model's runs
#   scripts/conform.sh file.trace ...   those traces alone
#   scripts/conform.sh plants           traces can fail: on each of COUNT seeds (default 10) from FIRST
#                                       (default 0) whose unplanted trace passes, each plant of PLANTS
#                                       (default all of conformPlants and resendPlants, the latter in the
#                                       resending run), one row each; a run stops at its
#                                       first broken invariant, or goes on with CONFORM_RUNON=1, failing
#                                       when a seed's baseline fails or a plant the check catches fires
#                                       on some seed and is rejected on none, or over seeds 0 to 39 fires
#                                       on none; then the late repair's scripted trace, failing unless
#                                       it passes and its repairLate trace finds no step for a line; then each voter plant's
#                                       trace and its unplanted baseline, failing when a baseline fails,
#                                       a trace gives no data or verdict, or a plant whose rule the check
#                                       catches passes; then the lease plants, as the epoch plants but
#                                       failing too when a plant trace gives no data or verdict; then the
#                                       recall plants
#   scripts/conform.sh plants lease     the lease plants alone
#   scripts/conform.sh plants recall    the recall plants alone: the file client's scripted trace passes, and
#                                       under each of them is rejected at a line
#   scripts/conform.sh plants resend|slow|rest|rest1|rest2
#                                       a part of the plants: the resend plants; the primary-change
#                                       plants of pslow, then the late repair, voter and lease plants; the other
#                                       primary-change plants, or those of them named before "o" (rest1)
#                                       or from it (rest2), as the gate's four jobs run them
# Each trace is one light TLC process with its own directory: one worker, HEAP (default 2g), TLC_SECONDS
# (default 400). JOBS (default 1) of them run at once, and the lines print in order when all are done; with
# FAIL_FAST=1, as the gate's sweep runs it, the first trace that fails and expected does not list prints its line and
# ends the run, unordered; plants ignore it, as their traces are meant to fail.
# DEADLINE=seconds ends the run that long after it starts: a trace still unchecked then gives no verdict,
# so every line prints before a job's timeout, and the run fails.
# CONFORM_FILES (default 4) is how many files of each of the recall model's runs give a trace.
# KEEP=dir keeps the traces and data, and skips a check whose spec and data have not changed.
# SPEC_SET="Name = value; ..." sets constants of the trace's configuration: a spec variant, as a
# negative configuration's, for scripts/triage-test.sh.
# A run ends with what its passing traces covered: "cover" rows of each action taken and the actions no
# trace took, and each trace's rows stay in its directory's cover file.
# A failure the run accepts, a seeded trace's or a plant's, is listed in `expected` below: "<trace or plant>: <its
# FAIL line's start>|<issue>, why". The run prints it as an expected failure, any other failure fails it, and a
# listed trace or plant that passes is printed for its entry to be removed. A trace that times out is listed by
# "no verdict after", so that a TLC crash ("no verdict: TLC exited") still fails. CONFORM_EXPECTED adds entries, a line
# each, for the tests.

# expected: the failures of the nightly window on main, seeds 0 to 299 of the gate's RUN and the plants on 0 to 39.
expected=()
set -euo pipefail
cd "$(dirname "$0")/.."
# Many of chunkstore's TestConform* tests are parallel: at go test's default of one per core, the run
# peaks at 2.4 GB on the M4 Pro; at two it peaks at 0.6 GB and takes no longer.
export GOFLAGS="${GOFLAGS:+$GOFLAGS }-parallel=2"

jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-$(sed -n 's/^version=//p' scripts/models.sh).jar
[ -f "$jar" ] || scripts/models.sh fetch
end=
[ -z "${DEADLINE:-}" ] || end=$(($(date +%s) + DEADLINE))

# expected, a line each, for the jobs each runs.
EXPECTED=$(printf '%s\n' ${expected[@]+"${expected[@]}"} "${CONFORM_EXPECTED:-}")
export EXPECTED
[ "${1:-}" != plants ] || unset FAIL_FAST

# excused prints and succeeds when FAIL line $2 of trace or plant $1 is listed in expected.
excused() {
	local x
	while IFS= read -r x; do
		if [[ -n $x && ${x%%:*} == "$1" && $2 == "FAIL ${x%%|*}"* ]]; then
			echo "expected failure: $x"
			return 0
		fi
	done <<<"$EXPECTED"
	return 1
}

# passed prints each entry of expected that lists trace or plant $1, which passed, for its removal.
passed() {
	local x
	while IFS= read -r x; do [ -z "$x" ] || [ "${x%%:*}" != "$1" ] || echo "listed as expected to fail, passed: $x"; done <<<"$EXPECTED"
}

# late reports, with a FAIL line, whether the deadline cut or skipped a trace's check.
late() {
	[ -f "$tmp/late" ] || return 1
	echo "FAIL the run passed its deadline of ${DEADLINE}s: a trace it had not checked gives no verdict"
}

tmp=${KEEP:-$(mktemp -d)}
mkdir -p "$tmp/traces"
[ -n "${KEEP:-}" ] || trap 'rm -rf "$tmp"' EXIT
tmp=$(cd "$tmp" && pwd)
rm -f "$tmp/late"

# model prints the model trace $1 is checked against, and spec the name of its trace spec: a lease trace's is
# trace_lease, of the epoch model.
model() { case $(basename "$1") in voters-*) echo voters ;; recall-*) echo recall ;; *) echo epoch ;; esac; }
spec() { case $(basename "$1") in lease-*) echo lease ;; *) model "$1" ;; esac; }

# steps prints a data module's trace lines.
steps() { sed -n '/^Trace == <</,$p' "$1" | sed '1d;$d' | sed '$d'; }

# data writes trace $1's data module into its check directory.
data() {
	name=$(basename "$1" .trace)
	dir=$tmp/check/$name
	mkdir -p "$dir"
	case $(spec "$1") in voters) tool=votersdata ;; recall) tool=recalldata ;; lease) tool=leasedata ;; *) tool=tracedata ;; esac
	if ! "$tmp/$tool" "$1" >"$dir/data.new"; then
		rm -f "$dir/data.new" "$dir/verdict"
		return 1
	fi
}

# check has TLC take the data module of trace $1, saving its verdict as $dir/verdict: "ok ...", the safety invariant a line broke, or the line no state could take. A check with no verdict is not kept, since a longer limit may give one.
check() {
	name=$(basename "$1" .trace)
	dir=$tmp/check/$name
	m=$(model "$1")
	t=$(spec "$1")
	set -- "models/$m/$m.tla" "models/$m/trace_$t.tla" "models/$m/trace_$t.cfg"
	key=$({ cat "$@" "$dir/data.new"; echo "${SPEC_SET:-}"; } | cksum)
	if [ -f "$dir/verdict" ] && [ "$(cat "$dir/key" 2>/dev/null)" = "$key" ]; then
		grep -q '^ok' "$dir/verdict"
		return
	fi
	rm -f "$dir/verdict"
	mv "$dir/data.new" "$dir/trace_data.tla"
	cp "$@" "$dir"
	perl -pi -e 'for my $a (split /;\s*/, $ENV{SPEC_SET} // "") { my ($n) = $a =~ /^(\w+)/; s/^(\s*)$n = .*/$1$a/ }' "$dir/trace_$t.cfg"
	total=$(steps "$dir/trace_data.tla" | wc -l | tr -d ' ')
	start=$SECONDS
	limit=${TLC_SECONDS:-400}
	[ -z "$end" ] || limit=$((end - $(date +%s) < limit ? end - $(date +%s) : limit))
	if [ "$limit" -le 0 ]; then
		echo "no verdict, the run passed its deadline" >"$dir/verdict"
		rm -f "$dir/key"
		: >"$tmp/late"
		return 1
	fi
	# TLC recurses over a long trace's steps, past Linux x86-64's default stack of 1 MB.
	# TLC unpacks its standard modules into java.io.tmpdir and deletes them on exit, so a shared one fails a parse beside it.
	mkdir -p "$dir/tmp"
	rc=0
	(cd "$dir" && perl -e 'alarm shift; exec @ARGV or die "exec $ARGV[0]: $!\n"' "$limit" java -Xmx"${HEAP:-2g}" -Xss16m -Djava.io.tmpdir="$dir/tmp" -XX:+UseSerialGC -cp "$jar" tlc2.TLC -workers 1 -config "trace_$t.cfg" "trace_$t.tla") >"$dir/out" 2>&1 || rc=$?
	# 142 is the alarm's SIGALRM: TLC ran out of the limit, which the deadline cut short.
	[ "$rc" != 142 ] || [ "$limit" -ge "${TLC_SECONDS:-400}" ] || : >"$tmp/late"
	rm -rf "$dir/states" "$dir/tmp"
	secs=$((SECONDS - start))
	broken=$(sed -n 's/^Error: Invariant \([A-Za-z]*\) is violated.*/\1/p' "$dir/out" | head -1)
	depth=$(sed -n 's/.*depth of the complete state graph search is \([0-9]*\).*/\1/p' "$dir/out")
	if [ "$broken" = TraceIncomplete ]; then
		echo "ok $total lines, ${secs}s" >"$dir/verdict"
	elif [ -n "$broken" ]; then
		at=$(($(sed -n 's/^\/\\ line = \([0-9]*\)$/\1/p' "$dir/out" | tail -1) - 1))
		# A trace spec checks some model invariants only once the trace is taken, as AtEnd<X> == line <= Len(Trace) \/ <the invariant>.
		broken=$(sed -nE "s#^$broken == line <= Len\(Trace\) \\\\/ ([A-Za-z0-9_]+)\$#\1#p" "$dir/trace_$t.tla" | grep . || echo "$broken")
		{
			echo "invariant $broken broken by line $at of $total, ${secs}s"
			steps "$dir/trace_data.tla" | sed -n "${at}p"
		} >"$dir/verdict"
	elif grep -q '^Error: Deadlock reached' "$dir/out"; then
		# A trace spec checking for deadlock takes one behavior, so its state with no step is at the line none could take.
		at=$(sed -n 's/^\/\\ line = \([0-9]*\)$/\1/p' "$dir/out" | tail -1)
		{
			echo "no step for line $at of $total, ${secs}s"
			steps "$dir/trace_data.tla" | sed -n "${at}p"
		} >"$dir/verdict"
	elif [ -n "$depth" ]; then
		# A trace spec whose steps between lines are the search's to place prints each line it reaches.
		at=$(sed -n 's/^<<"line", \([0-9]*\)>>$/\1/p' "$dir/out" | tail -1)
		depth=${at:-$depth}
		{
			echo "no step for line $depth of $total, ${secs}s"
			steps "$dir/trace_data.tla" | sed -n "${depth}p"
		} >"$dir/verdict"
	else
		{
			if [ "$rc" = 142 ]; then echo "no verdict after ${secs}s"; else echo "no verdict: TLC exited $rc after ${secs}s"; fi
			grep -m1 -E 'Exception|Error' "$dir/out" || true
			tail -20 "$dir/out"
		} >"$dir/verdict"
		rm -f "$dir/key"
		return 1
	fi
	echo "$key" >"$dir/key"
	grep -q '^ok' "$dir/verdict"
}

# cover leaves in $dir/cover a row for each spec change a passing trace's lines name: action, line kind, lines that took it, lines that stuttered. The behavior TLC prints for a pass is the one it found: a step takes the line the state before it is at, and stutters when no variable of the spec moves; a lease trace's tick line takes one Tick per deadline it passes.
cover() {
	dir=$tmp/check/$(basename "$1" .trace)
	m=$(model "$1")
	# The recall trace spec names the action of each step itself.
	if [ "$m" = recall ]; then
		sed -n 's/^\/\\ took = "\([A-Za-z][A-Za-z]*\)"$/\1/p' "$dir/out" | sort | uniq -c |
			awk '$2 == "stutter" { print "- line 0", $1; next } { print $2, "line", $1, 0 }' >"$dir/cover"
		return
	fi
	{
		[ "$m" = voters ] || sed -n '/^TPlan ==/,/^TWrites ==/p' "$dir/trace_data.tla" | sed -n '/^TWrites/d;s/^[^"]*"\([a-z]*\)".*/P \1/p'
		steps "$dir/trace_data.tla" | sed -e 's/^[^"]*"\([a-z]*\)".*heard |-> FALSE.*/L \1.lost/;t' -e 's/^[^"]*"\([a-z]*\)".*/L \1/'
		cat "$dir/out"
	} | awk -v model="$m" '
		function step() {
			if (n > 0) {
				k = kind[pln == "" ? n : pln]
				if (k == "plan") k = k "." plan[++p]
				if (cur == prev) stutter[k]++; else took[k]++
				seen[k] = 1
			}
			prev = cur; cur = ""; pln = ln; n++
		}
		BEGIN {
			split("fold Fold renew Renew adopt Adopt send Send order Order logged Deliver ownlogged OwnLogged committed Answer maydeliver Deliver unready MemberFail " \
				"gone GoneRefuses pastrefused PastRefuses gonerecover GoneRefusesRecovery mayfail OwnFail ownfail OwnFail full FullRefuses " \
				"fill Fill failfull FailFull restart Restart format Format recovered Recover recoveredlate Recover mayrecover Recover mayreplay RecoverReplay " \
				"reported ReportRecovered ask AskNext restartask RestartAsk peer Peer activate Activate plan.mark MarkDisk " \
				"plan.replace Replace plan.rotate Rotate plan.add Add plan.remove Remove plan.stay Stay plan.drop Drop plan.refill Refill " \
				"plan.minlive SetMinLive plan.edit Edit lost Lost committed.lost LoseAnswer reanswer Reanswer reanswer.lost LoseReanswer " \
				"stale Stale trim Trim reanswered check staled check resends check rot RotBlock " \
				"grant RoundTrip beat Beat sendhb SendHb recvhb RecvHb suspend Suspend wake Wake hide Wake pause Freeze thaw Thaw tick Tick held check", m)
			if (model == "voters")
				split("elect Elect transfer Transfer addlearner AddLearner swap Swap leave Leave replicate Replicate commit Commit " \
					"apply Apply removed Apply notice Notice delete Delete crash Crash restart Restart halt Halt die Die " \
					"fortify Fortify lapse Lapse askleader AskLeader handofffails HandOffFails", m)
			for (i = 1; i in m; i += 2) action[m[i]] = m[i + 1]
		}
		!on && $1 == "P" && NF == 2 { plan[++np] = $2; next }
		!on && $1 == "L" && NF == 2 { kind[++nl] = $2; next }
		/^State [0-9]+:/ { if (on) step(); on = 1; next }
		/^[0-9]+ states generated/ { if (on) step(); on = 0; next }
		!on { next }
		/^\/\\ line = / { ln = $4 }
		/^\/\\ (line|healed) / { skip = 1; next }
		/^\/\\ / { skip = 0 }
		!skip { cur = cur $0 "\n" }
		END { for (k in seen) print (k in action ? action[k] : "-"), k, took[k] + 0, stutter[k] + 0 }
	' | sort >"$dir/cover.new"
	mv "$dir/cover.new" "$dir/cover"
}

# coverage prints, summed over the passing traces of the arguments, each action taken with its real steps, and the actions of Next no trace took.
coverage() {
	for f in "$@"; do
		c=$tmp/check/$(basename "$f" .trace)/cover
		[ ! -f "$c" ] || sed "s/^/$(model "$f") /" "$c"
	done | awk '
		{ m[$1] = 1; $0 = substr($0, length($1) + 2) }
		{ took[$1 " " $2] += $3; stutter[$1 " " $2] += $4; if ($3) traces[$1 " " $2]++; if ($3) done[$1] = 1 }
		END {
			for (k in took) print "cover", k, took[k], "real,", stutter[k], "stutter,", traces[k] + 0, "traces"
			if ("voters" in m) {
				n = split("Replicate Fortify Commit Leave Apply Restart AskLeader AddLearner Swap Promote Remove Delete DeleteOnPlan Crash Reset Halt Die " \
					"Notice Elect Transfer HandOffFails Lapse Wipe Start", a)
				# Untaken, with why: Promote and Remove, as the traces have one plan, which swaps one voter for another; Reset, as the trace spec maps no in-place restart; DeleteOnPlan, enabled only with DeleteOnCommitted off; HandOffFails, which needs a
				# halted leader stepping down in the term its hand-off failed in, as the halted-silent plant baseline does;
				# Wipe and Start, as the traces are of raftshard groups, which never lose a log, and start with every log
				# made; the ask is CtlAsk in meta, which no trace records.
				never = ""
				for (i = 1; i <= n; i++) if (!(a[i] in done)) never = never " " a[i]
				print "voters never taken:" never
			}
			if ("recall" in m) {
				n = split("Open Write Close CommitSend CommitLand CommitAnswer CommitRefused CommitLost Fsync SetTimes Grant Settle ReleaseStart PeerLock PeerUnlock ReleaseEnd " \
					"Truncate Grows DrainAsk DrainTake DrainFlushed DrainAnswer Punch LeaseEnd Fence", a)
				# Of the spec, no line is a read (ReadCached, AttrReply, ReadDirect, ReadUnderLock, ReadStale, MapRead,
				# Map, Stat, AttrExpire) or a pause; the steps of the cache modes and the append key (Recalled to
				# RaiseDone, AppendTake to AppendCommit, WriteStale) are not built, nor is an owner failover recorded.
				# PeerUnlock: the code ends a release as kept once another process has the lock, before that one unlocks.
				never = ""
				for (i = 1; i <= n; i++) if (!(a[i] in done)) never = never " " a[i]
				print "recall never taken:" never
			}
			if (!("epoch" in m)) exit
			# Untaken, with why: Persist, compressed into Peer; CounterOut, which needs a chunk at 1,000,000 versions;
			# MemberFail, taken only on a refusal by a store not serving, and Stale, which no traced run reaches;
			# FullRefuses, as the traced full disk is the primary, whose own log fails its writes;
			# AskNext, whose lines find the ask already made; GoneRefusesRecovery, whose refusals land after the
			# interval ended; Refuse, which has no record; SetMinLive, Die, ApplyFence, Isolate, Split and GiveUp, which no
			# traced run does; Fortify to StepDown, as MaxTerm is 0. The lease traces have one grantor and fault
			# only the holder, whose clocks run exact, on pairs whose messages arrive as sent: OpenGrant and
			# OpenLapse need Clocks off, which the epoch traces have but record no lease of; Ask, Grant and
			# RecvGrant a stopped grantor or a slow pair; GrantRefused a grantor in its restart wait or a holder
			# table older than the grantor table; EndWait, Restart and Reboot a restart; RateStep a rate step;
			# NetFault a partition. Also unreached: a second grantor, a stop in place and a running holder whose
			# lease ends before it renews. Known discrepancies: the code renews and the grantor heartbeats on
			# CLOCK_BOOTTIME where the spec does on real time, so a slewed holder fails at its first renewal; the
			# harness heartbeats every holder ever granted, as the spec does, where the code heartbeats only live
			# grants (Grantor.Granting); a window bound pairs other grants than the first and newest of the spec;
			# after a partition the code asks a heartbeat after its last lost ask where the spec asks at once.
			never = ""
			n = split("Fold Renew Adopt Peer Activate CounterOut AskNext RestartAsk ReportRecovered Persist Recover Send Order Refuse Deliver PastRefuses OwnLogged Answer " \
				"Fortify BootUp MarkDisk Replace Rotate Add Remove Drop Stay Refill Lost GiveUp SetMinLive Split Edit Die ApplyFence Isolate MemberFail GoneRefuses GoneRefusesRecovery OwnFail " \
				"Fill FailFull FullRefuses LoseAnswer Reanswer LoseReanswer Stale Trim OpenGrant OpenLapse Suspend Wake Freeze Thaw RateStep Restart Reboot Format NetFault Elect Transfer StepDown " \
				"Ask Grant GrantRefused SendHb RecvGrant RecvHb RoundTrip Beat EndWait Tick", a)
			for (i = 1; i <= n; i++) if (!(a[i] in done)) never = never " " a[i]
			print "never taken:" never
		}
	' | sort
}

# plain leaves trace $1's result line in its directory.
plain() {
	name=$(basename "$1" .trace)
	dir=$tmp/check/$name
	mkdir -p "$dir"
	if ! data "$1"; then
		echo "FAIL $name: no data"
	elif check "$1"; then
		cover "$1"
		echo "ok   $name: $(sed 's/^ok //' "$dir/verdict")"
	else
		echo "FAIL $name: $(cat "$dir/verdict")"
	fi >"$dir/line.new"
	mv "$dir/line.new" "$dir/line"
	# FAIL_FAST (the gate's): a failure expected does not excuse ends the run now, every job of each with it.
	if [ -n "${FAIL_FAST:-}" ] && ! grep -q '^ok' "$dir/line" && ! excused "$name" "$(head -1 "$dir/line")" >/dev/null; then
		cat "$dir/line"
		kill -- -"$PPID" 2>/dev/null
		exit 255
	fi
}

# baseline prints the unplanted run plant $1 is set in: the resending primary-change run for a resend plant.
baseline() { case " $rplants " in *" $1 "*) echo resend ;; *) echo primaries ;; esac; }

# planted leaves plant trace $1's table row in its directory, against its seed's baseline.
planted() {
	name=$(basename "$1" .trace)
	dir=$tmp/check/$name
	mkdir -p "$dir"
	base=$tmp/check/$(baseline "${name%-*}")-${name##*-}/base.lines
	stop=$(head -1 "${1%.trace}.stop" | cut -c1-80)
	(
		if ! data "$1"; then
			echo "$name: NO DATA, stop: $stop"
			exit 0
		fi
		steps "$dir/data.new" >"$dir/plant.lines"
		same=$(cmp "$base" "$dir/plant.lines" 2>&1 || true)
		case $same in
		*"EOF on "*base.lines*) first=$(($(wc -l <"$base") + 1)) ;;
		*" line "*) first=$(echo "$same" | sed 's/.* line \([0-9]*\).*/\1/') ;;
		*)
			echo "$name: not fired, $(wc -l <"$dir/plant.lines" | tr -d ' ') lines are a prefix of the baseline's, stop: $stop"
			exit 0
			;;
		esac
		if check "$1"; then
			echo "$name: PASSED, fired at line $first, $(cat "$dir/verdict"), stop: $stop"
		elif grep -q '^no verdict' "$dir/verdict"; then
			echo "$name: NO VERDICT, fired at line $first, $(head -1 "$dir/verdict"), stop: $stop"
		else
			echo "$name: rejected, fired at line $first, stop: $stop: $(cut -c1-200 "$dir/verdict" | tr '\n' ' ')"
		fi
	) >"$dir/line.new"
	mv "$dir/line.new" "$dir/line"
}

# each runs function $1 on each later argument, JOBS at a time, each in its own process.
each() {
	fn=$1
	shift
	[ $# -gt 0 ] || return 0
	export -f steps data check cover plain planted
	export -f model spec baseline excused
	export tmp jar end rplants
	# In a process group of its own (set -m), which a FAIL_FAST failure ends.
	set -m
	xargs -0 -n 1 -P "${JOBS:-1}" "$BASH" -c 'set -euo pipefail; "$@"' each "$fn" < <(printf '%s\0' "$@")
}

# The resend table's plants, set in the resending primary-change run.
rplants="noResendTable resendAtOnce resendBeforeHolds writerAtLog noWatermark trimOnAnswer recoveryForgetsIds recoveryLiveOnly"
# The primary-change plants whose traces take about half of those plants' TLC time on seeds 0 to 9, so that each
# part takes about as long as the resend plants.
pslow="fenceOnArrival neverAsk coverAtRead recoverSelfOnly memberNoAsk editKeepsInterval"

# mine succeeds when plant $1 is one of PLANTS (default all) and of the plants part $part runs (default all).
mine() {
	[ -z "${PLANTS:-}" ] || case " $PLANTS " in *" $1 "*) ;; *) return 1 ;; esac
	local kind slow=no
	kind=$(baseline "$1")
	case " $pslow " in *" $1 "*) slow=yes ;; esac
	case $part in
	resend) [ "$kind" = resend ] ;;
	slow) [ $slow = yes ] ;;
	rest) [ "$kind" = primaries ] && [ $slow = no ] ;;
	rest1) [ "$kind" = primaries ] && [ $slow = no ] && [[ $1 < o ]] ;;
	rest2) [ "$kind" = primaries ] && [ $slow = no ] && ! [[ $1 < o ]] ;;
	esac
}

# leaseplants checks each seed's lease trace and, on seeds whose trace passes, the trace under each lease plant of PLANTS
# (default all): internal/lease's leaseConformPlants and noResumeMargin, a holder with Resume 0. The lease trace compares
# the lease and grant the code holds, at each change and every whole second, with the spec's, so a plant that changes
# one is rejected; lcaught lists those, each firing on some of seeds 0 to 9. Each plant's row per seed says whether it fired
# and TLC's verdict; only a broken invariant or a line no state takes counts as a rejection, and a missing trace, no data or
# no verdict fails the plant. noResumedEnd fires on none: every fault
# lasts a whole second or more, so a heartbeat queues for the stopped holder and, delivered after the wake, trips the
# step check, which ends the lease whether or not Resumed does. noStepCheck and stepOnGrantsOnly fire on the same seeds
# and are rejected at the same heartbeat, as no grant trips the step check, so the run does not tell them apart.
leaseplants() {
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces go test -count=1 ./internal/lease -run '^(TestConformLease|TestLeasePlantsKeepTraces)$' \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	go build -o "$tmp/leasedata" ./tools/leasedata
	lcaught="slowerClock fasterClock beforeBound widenLate marginExact noStepCheck stepOnGrantsOnly halfStep checkBeforeBound noResumeMargin"
	lplants=
	for plant in $lcaught noResumedEnd; do
		[ -z "${PLANTS:-}" ] || case " $PLANTS " in *" $plant "*) ;; *) continue ;; esac
		lplants="$lplants $plant"
	done
	seeds=$(seq "${FIRST:-0}" $((${FIRST:-0} + ${COUNT:-10} - 1)))
	each plain "$tmp"/traces/lease-[0-9]*.trace
	rows=()
	for seed in $seeds; do
		dir=$tmp/check/lease-$seed
		cat "$dir/line"
		if ! grep -q '^ok' "$dir/line"; then
			failed=1
			continue
		fi
		for plant in $lplants; do rows+=("$tmp/traces/lease-plant-$plant-$seed.trace"); done
	done
	each plain ${rows[@]+"${rows[@]}"}
	for plant in $lplants; do
		fired=0 rejected=0 none=0
		for seed in $seeds; do
			f=$tmp/traces/lease-plant-$plant-$seed.trace
			grep -q '^ok' "$tmp/check/lease-$seed/line" || continue
			if [ -f "$f" ] && cmp -s "$tmp/traces/lease-$seed.trace" "$f"; then
				echo "lease-plant-$plant-$seed: not fired"
				continue
			fi
			line=$(head -1 "$tmp/check/lease-plant-$plant-$seed/line" 2>/dev/null || echo "no line")
			case $line in
			"ok   "*) fired=$((fired + 1)) v=PASSED ;;
			*": no step for line "* | *": invariant "*" broken by line "*) fired=$((fired + 1)) rejected=$((rejected + 1)) v=rejected ;;
			*) none=$((none + 1)) v="NO VERDICT" ;;
			esac
			echo "lease-plant-$plant-$seed: $v, ${line#*"lease-plant-$plant-$seed: "}"
		done
		case " $lcaught " in *" $plant "*) want=caught ;; *) want="not caught" ;; esac
		if [ $none -gt 0 ]; then
			echo "FAIL lease $plant: no data or no verdict on $none seeds, rejected on $rejected of the $fired seeds with a verdict it fired on"
			failed=1
		elif [ "$want" != caught ]; then
			echo "lease $plant: not caught, rejected on $rejected of the $fired seeds it fired on"
		elif [ $fired -eq 0 ] && [ "${FIRST:-0}" -eq 0 ] && [ "${COUNT:-10}" -ge 40 ]; then
			echo "FAIL lease $plant: fired on none of seeds 0 to 39, where the record has it fire"
			failed=1
		elif [ $fired -eq 0 ]; then
			echo "lease $plant: no evidence, fired on none of these seeds"
		elif [ $rejected -eq 0 ]; then
			echo "FAIL lease $plant: fired on $fired seeds and rejected on none, a plant expected rejected"
			failed=1
		else
			echo "lease $plant: caught, rejected on $rejected of the $fired seeds it fired on"
		fi
	done
	coverage "$tmp"/traces/lease-[0-9]*.trace
}

# recallplants checks the file client's scripted trace, and that it is rejected at a line under each rule of
# internal/fsclient's recallPlants taken from the code.
recallplants() {
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces go test -count=1 ./internal/fsclient -run '^(TestConformScriptedRecall|TestRecallPlantsKeepTraces)$'
	go build -o "$tmp/recalldata" ./tools/recalldata
	each plain "$tmp"/traces/recall-*.trace
	if ! grep -q '^ok' "$tmp/check/recall-scripted/line"; then
		echo "FAIL recall plants: no evidence, their baseline fails: $(head -1 "$tmp/check/recall-scripted/line")"
		failed=1
		return
	fi
	for f in "$tmp"/traces/recall-plant-*.trace; do
		name=$(basename "$f" .trace)
		line=$(tr '\n' ' ' <"$tmp/check/$name/line")
		case $line in
		*": no step for line "* | *": invariant "*" broken by line "*) echo "${name#recall-plant-}: caught, ${line#*"$name: "}" ;;
		*)
			echo "FAIL ${name#recall-plant-}: a plant expected rejected at a line, $line"
			failed=1
			;;
		esac
	done
}

if [ "${1:-}" = plants ] && { [ "${2:-}" = lease ] || [ "${2:-}" = recall ]; }; then
	failed=0
	"${2}plants"
	! late || failed=1
	exit $failed
fi

if [ "${1:-}" = plants ]; then
	# The plants' 40 seeds take 450 s of go test on the M4 Pro and past go test's default 10 minutes on a
	# hosted runner.
	part=${2:-}
	want=${PLANTS:-}
	case $part in
	"") tests='TestPlantsKeepTraces|TestConformResendSeeds|TestResendPlantsKeepTraces' kinds="primaries resend" ;;
	resend) tests='TestConformResendSeeds|TestResendPlantsKeepTraces' kinds=resend ;;
	slow) tests=TestPlantsKeepTraces kinds=primaries want=${PLANTS:-$pslow} ;;
	rest | rest1 | rest2) tests=TestPlantsKeepTraces kinds=primaries ;;
	*)
		echo "conform.sh: no plants part $part" >&2
		exit 2
		;;
	esac
	rm -f "$tmp"/traces/*
	# The resend plants run on steady clocks, so their unplanted baselines do too.
	CONFORM_STEADY=1 CONFORM_DIR=$tmp/traces CONFORM_PLANTS=$want GOMEMLIMIT=4GiB go test -p 4 -timeout 60m ./internal/chunkstore -run "^($tests)\$" \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	for f in "$tmp"/traces/*.trace; do
		name=$(basename "$f" .trace)
		case ${name%-*} in primaries | resend) ;; *) mine "${name%-*}" || rm "$f" ;; esac
	done
	go build -o "$tmp/tracedata" ./tools/tracedata
	seeds=$(seq "${FIRST:-0}" $((${FIRST:-0} + ${COUNT:-10} - 1)))
	bases=()
	for seed in $seeds; do
		for b in $kinds; do bases+=("$tmp/traces/$b-$seed.trace"); done
	done
	each plain "${bases[@]}"
	rows=()
	for seed in $seeds; do
		for b in $kinds; do
			dir=$tmp/check/$b-$seed
			if grep -q '^ok' "$dir/verdict"; then steps "$dir/trace_data.tla" >"$dir/base.lines"; fi
		done
		for f in "$tmp"/traces/*-"$seed".trace; do
			name=$(basename "$f" .trace)
			case $name in primaries-* | resend-*) continue ;; esac
			if grep -q '^ok' "$tmp/check/$(baseline "${name%-*}")-$seed/verdict"; then rows+=("$f"); fi
		done
	done
	each planted ${rows[@]+"${rows[@]}"}
	failed=0
	for seed in $seeds; do
		for b in $kinds; do
			dir=$tmp/check/$b-$seed
			if ! grep -q '^ok' "$dir/verdict"; then
				echo "FAIL seed $seed: $b baseline fails, no evidence: $(head -1 "$dir/verdict")"
				failed=1
				continue
			fi
			echo "seed $seed: $b baseline passes, $(cat "$dir/verdict")"
			for f in "$tmp"/traces/*-"$seed".trace; do
				name=$(basename "$f" .trace)
				case $name in primaries-* | resend-*) continue ;; esac
				if [ "$(baseline "${name%-*}")" = "$b" ]; then cat "$tmp/check/$name/line"; fi
			done
		done
	done
	# The epoch plants whose trace TLC rejects on some seed they fire on, each firing on some of seeds 0 to 39; most fire
	# on a few seeds in 40, so another window may have none, and some pass on a seed they fire on.
	ecaught="activateEarly mergeWhileLacking mergeOnDropped editKeepsInterval peerInOldInterval oldReport
		recoverFromListed noDegradedHold ownInterval reportDecided removeOnActivation sendEpoch goneWhileUp
		noResendTable resendAtOnce resendBeforeHolds writerAtLog trimOnAnswer recoveryForgetsIds recoveryLiveOnly"
	for plant in $ecaught; do
		mine "$plant" || continue
		fired=0 rejected=0
		for seed in $seeds; do
			line=$tmp/check/$plant-$seed/line
			grep -q '^ok' "$tmp/check/$(baseline "$plant")-$seed/verdict" && [ -f "$line" ] || continue
			case $(head -1 "$line") in
			*": not fired,"* | *": NO DATA,"*) ;;
			*": rejected,"*) fired=$((fired + 1)) rejected=$((rejected + 1)) ;;
			*) fired=$((fired + 1)) ;;
			esac
		done
		if [ $fired -eq 0 ] && [ "${FIRST:-0}" -eq 0 ] && [ "${COUNT:-10}" -ge 40 ]; then
			l="FAIL $plant: fired on none of seeds 0 to 39, where the record has it fire"
			echo "$l"
			excused "$plant" "$l" || failed=1
		elif [ $fired -eq 0 ]; then
			echo "$plant: no evidence, fired on none of these seeds"
		elif [ $rejected -eq 0 ]; then
			l="FAIL $plant: fired on $fired seeds and rejected on none, a plant expected rejected"
			echo "$l"
			excused "$plant" "$l" || failed=1
		else
			echo "$plant: caught, rejected on $rejected of the $fired seeds it fired on"
			passed "$plant"
		fi
	done
	case $part in resend | rest | rest1 | rest2)
		! late || failed=1
		exit $failed
		;;
	esac
	# The late repair's scripted trace passes and, under repairLate, TLC finds no step for its second repaired line.
	if [ -z "${PLANTS:-}" ] || [[ " $PLANTS " == *" repairLate "* ]]; then
		rm -f "$tmp"/traces/*
		CONFORM_DIR=$tmp/traces CONFORM_PLANTS=repairLate go test -count=1 ./internal/chunkstore -run '^TestConformScriptedRepair$'
		each plain "$tmp"/traces/scripted-repair.trace "$tmp"/traces/scripted-repair-late.trace
		base=$(head -1 "$tmp"/check/scripted-repair/line) late=$(head -1 "$tmp"/check/scripted-repair-late/line)
		if [[ $base != ok* ]]; then
			echo "FAIL repairLate: no evidence, its baseline fails: $base"
			failed=1
		elif [[ $late != *": no step for line "* ]]; then
			echo "FAIL repairLate: a plant expected rejected at a line, $late"
			failed=1
		else
			echo "repairLate: caught, $late"
		fi
	fi
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -count=1 -timeout 60m ./internal/raftshard -run '^TestVoterPlantsKeepTraces$'
	go build -o "$tmp/votersdata" ./tools/votersdata
	each plain "$tmp"/traces/voters-*.trace
	# The voter plants whose trace TLC rejects at the planted step; the others may pass.
	caught=" campaign-unapplied restart-commit-at-base hard-state-old voter-first eager joint-one-half one-at-a-time delete-on-plan notice-any-index notice-non-member disloyal "
	for f in "$tmp"/traces/voters-*.trace; do
		name=$(basename "$f" .trace)
		dir=$tmp/check/$name
		if [ "${name#voters-plant-}" = "$name" ]; then
			cat "$dir/line"
			grep -q '^ok' "$dir/line" || failed=1
			continue
		fi
		plant=${name#voters-plant-}
		plant=${plant%-*}
		expect="not caught"
		case $caught in *" $plant "*) expect=caught ;; esac
		case $(head -1 "$dir/line") in
		"ok   "*) verdict=PASSED ;;
		*": no step for line "* | *": invariant "*" broken by line "*) verdict=rejected ;;
		*)
			echo "ERROR $(tr '\n' ' ' <"$dir/line")"
			failed=1
			continue
			;;
		esac
		basedir=$tmp/check/voters-base-${name#voters-plant-}
		if grep -q '^ok' "$basedir/line"; then
			steps "$basedir/trace_data.tla" >"$dir/base.lines"
			steps "$dir/trace_data.tla" >"$dir/plant.lines"
			same=$(cmp "$dir/base.lines" "$dir/plant.lines" 2>&1 || true)
			case $same in
			*"EOF on "*base.lines*) fired="fired at line $(($(wc -l <"$dir/base.lines") + 1))" ;;
			*" line "*) fired="fired at line $(echo "$same" | sed 's/.* line \([0-9]*\).*/\1/')" ;;
			*) fired="not fired, its lines are a prefix of the baseline's" ;;
			esac
		else
			fired="no baseline to compare"
		fi
		row="$fired: $(sed "s/^[a-zA-Z]* *$name: //" "$dir/line" | cut -c1-200 | tr '\n' ' ')"
		if [ "$verdict $expect" = "PASSED caught" ]; then
			echo "FAIL $name: PASSED, a plant expected rejected, $row"
			failed=1
		else
			echo "$name: $verdict, $expect, $row"
		fi
	done
	coverage "$tmp"/traces/voters-*.trace
	leaseplants
	recallplants
	! late || failed=1
	exit $failed
fi

if [ $# -eq 0 ]; then
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/chunkstore \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/raftshard \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-50}"
	CONFORM_DIR=$tmp/traces go test -run "${RUN:-TestConform}" ./internal/lease -seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/fsclient \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	set -- "$tmp"/traces/*.trace
fi
go build -o "$tmp/tracedata" ./tools/tracedata
go build -o "$tmp/votersdata" ./tools/votersdata
go build -o "$tmp/leasedata" ./tools/leasedata
go build -o "$tmp/recalldata" ./tools/recalldata

each plain "$@"
failed=0
for f in "$@"; do
	name=$(basename "$f" .trace)
	line=$tmp/check/$name/line
	cat "$line"
	if grep -q '^ok' "$line"; then
		passed "$name"
	else
		excused "$name" "$(head -1 "$line")" || failed=1
	fi
done
coverage "$@"
! late || failed=1
exit $failed
