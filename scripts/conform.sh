#!/bin/bash
# Spec conformance: runs the simulator's conformance traces and has the TLC scripts/models.sh pins check each is a behavior
# of its model ("From spec to code" in docs/design/protocol-models.md): a trace named voters-* of models/voters/voters.tla,
# recall-* of models/recall/recall.tla, purge-* of models/purge/purge.tla, kept-* of models/keepbuf/keepbuf.tla, any other of models/epoch/epoch.tla. Not part of lint; the conform workflow runs it nightly, and the gate
# workflow for a change to a path in scripts/conform-paths.
#   scripts/conform.sh                  every trace of TestConform*, or of the test RUN names, seeded
#                                       ones over COUNT seeds from FIRST (default 0): by default 10 of
#                                       the epoch model's, 50 of the voter model's,
#                                       10 of each of the recall and purge models' runs
#                                       SEED=n runs seed n alone as in a range from 0, the nightly's:
#                                       one that starts past 0, as FIRST=n does, draws another simulated kernel
#   scripts/conform.sh file.trace ...   those traces alone
#   scripts/conform.sh plants           traces can fail: on each of COUNT seeds (default 10) from FIRST
#                                       (default 0) whose unplanted trace passes, each plant of PLANTS
#                                       (default all of conformPlants and resendPlants, the latter in the
#                                       resending run), one row each; a run stops at its
#                                       first broken invariant, or goes on with CONFORM_RUNON=1, failing
#                                       when a seed's baseline fails or a plant the check catches fires
#                                       on some seed and is rejected on none, or over seeds 0 to 39 fires
#                                       on none; then the scripted plants' traces (late repair, a listed image, lost answers, kept markers, late reports), failing unless
#                                       each run's passes and its planted one finds no step for a line; then each voter plant's
#                                       trace and its unplanted baseline, failing when a baseline fails,
#                                       a trace gives no data or verdict, or a plant whose rule the check
#                                       catches passes; then the lease plants, as the epoch plants but
#                                       failing too when a plant trace gives no data or verdict; then the
#                                       recall plants, the kept buffers' and the purge plants
#   scripts/conform.sh plants lease     the lease plants alone
#   scripts/conform.sh plants recall    the recall plants alone: the file client's scripted trace passes, and
#                                       under each of them is rejected at a line
#   scripts/conform.sh plants kept      the kept buffers' plants alone, as the recall plants
#   scripts/conform.sh plants purge     the purge plants alone: over COUNT seeds (default 10) from FIRST the traces
#                                       of the purge model's runs pass, and under each plant some seed's is
#                                       rejected at a line, as is each scripted one
#   scripts/conform.sh plants resend|slow|rest|rest1|rest2
#                                       a part of the plants: the resend plants, the scripted purge plants and the kept buffers'; the primary-change
#                                       plants of pslow, then the scripted, voter and lease plants; the other
#                                       primary-change plants, or those of them named before "o" (rest1)
#                                       or from it (rest2), as the gate's four jobs run them
#   scripts/conform.sh actions          only checks, as lint does, that every action of each model's Next is one a trace line
#                                       names or one scripts/conform-untaken.tsv says why none does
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

# kinds prints the line kinds of model $1's traces, each before the action of the model's Next that takes it.
kinds() {
	case $1 in
	epoch)
		echo "fold Fold foldrec FoldRecovered renew AnswerAsk adopt Adopt send Send order Order logged Deliver ownlogged OwnLogged committed Answer maydeliver Deliver unready UnheardRefuses" \
			"gone GoneRefuses pastrefused PastRefuses gonerecover GoneRefusesRecovery unreadyrecover GoneRefusesRecovery pastrecover PastRefusesRecovery mayfail OwnFail ownfail OwnFail full FullRefuses" \
			"fill Fill failfull FailFull fullread FullLate restart Restart format Format recovered Recover recoveredlate RecoverReplay recoveredlate.none RecoverLate" \
			"mayrecover Recover mayreplay RecoverReplay reported ReportRecovered ask AskNext restartask RestartAsk peer Peer persisted ReportActive activate Activate plan.mark MarkDisk" \
			"plan.replace Replace plan.rotate Rotate plan.add Add plan.remove Remove plan.stay Stay plan.drop Drop plan.refill Refill" \
			"plan.minlive SetMinLive plan.edit Edit lost LostPlanned committed.lost LoseAnswer reanswer Reanswer reanswer.lost LoseReanswer" \
			"stale Stale trim Trim reanswered check staled check resends check read check rot RotBlock" \
			"grant RoundTrip beat Beat sendhb SendHb recvhb RecvHb suspend Suspend wake Wake hide Wake pause Freeze thaw Thaw tick Tick held check"
		;;
	voters)
		echo "elect Elect transfer Transfer addlearner AddLearner promote Promote swap Swap leave Leave remove Remove replicate Replicate commit Commit" \
			"apply Apply removed Apply notice Notice delete Delete crash Crash restart Restart halt Halt die Die" \
			"fortify Fortify lapse Lapse askleader AskLeader handofffails HandOffFails"
		;;
	# Its trace spec names the action of each step itself (took): Open is OpenFirst or OpenMore, Grows and TimesOnly are that spec's own, AckFlushEnd trace_keepbuf's.
	recall | purge | keepbuf) grep -o "took' = \"[A-Z][A-Za-z]*" "models/$1/trace_$1.tla" | sed 's/.*"//' | { [ "$1" = purge ] && cat || grep -vx -e Open -e Grows -e TimesOnly -e AckFlushEnd; } | sort -u | sed 's/.*/& &/' ;;
	esac
}

# actions fails unless each action of the Next of each model with a trace spec, as scripts/next-actions.py reads it, is one a
# line kind names or has a row, with why, in scripts/conform-untaken.tsv, and each action either names is in Next.
actions() {
	local m next named x bad=0
	for m in $(printf '%s\n' models/*/trace_*.tla | cut -d/ -f2 | sort -u); do
		next=$(scripts/next-actions.py "$m" | sort -u)
		named=$({
			kinds "$m" | tr ' ' '\n' | grep '^[A-Z]' || true
			awk -F'\t' -v m="$m" '$1 == m && NF == 4 && $4 != "" { print $2 }' scripts/conform-untaken.tsv
		} | sort -u)
		for x in $(comm -23 <(echo "$next") <(echo "$named")); do
			echo "conform.sh: $m's Next takes $x, which no trace line names: give its line kind in kinds, or a row with why no trace takes it in scripts/conform-untaken.tsv" >&2
			bad=1
		done
		for x in $(comm -13 <(echo "$next") <(echo "$named")); do
			echo "conform.sh: $x is no action of $m's Next, but kinds or scripts/conform-untaken.tsv names it" >&2
			bad=1
		done
	done
	return $bad
}

if [ "${1:-}" = actions ]; then
	actions
	exit
fi

jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-$(sed -n 's/^version=//p' scripts/models.sh).jar
[ -f "$jar" ] || scripts/models-fetch.sh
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
model() { case $(basename "$1") in voters-*) echo voters ;; recall-*) echo recall ;; purge-*) echo purge ;; kept-*) echo keepbuf ;; *) echo epoch ;; esac; }
spec() { case $(basename "$1") in lease-*) echo lease ;; *) model "$1" ;; esac; }

# steps prints a data module's trace lines.
steps() { sed -n '/^Trace == <</,$p' "$1" | sed '1d;$d' | sed '$d'; }

# data writes trace $1's data module into its check directory.
data() {
	name=$(basename "$1" .trace)
	dir=$tmp/check/$name
	mkdir -p "$dir"
	case $(spec "$1") in voters) tool=votersdata ;; recall) tool=recalldata ;; purge) tool=purgedata ;; keepbuf) tool= ;; lease) tool=leasedata ;; *) tool=tracedata ;; esac
	if [ -z "$tool" ]; then
		cp "$1" "$dir/data.new" # The test writes the module itself, as its lines are what it sees, not records to map.
	elif ! "$tmp/$tool" "$1" >"$dir/data.new"; then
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
	# 137 is a SIGKILL, as of a machine out of memory beside other runs: that trace is checked once more, in what is left of its time.
	for _ in 1 2; do
		mkdir -p "$dir/tmp"
		rc=0
		(cd "$dir" && perl -e 'alarm shift; exec @ARGV or die "exec $ARGV[0]: $!\n"' "$((limit - SECONDS + start > 0 ? limit - SECONDS + start : 1))" java -Xmx"${HEAP:-2g}" -Xss16m -Djava.io.tmpdir="$dir/tmp" -XX:+UseSerialGC -cp "$jar" tlc2.TLC -workers 1 -config "trace_$t.cfg" "trace_$t.tla") >"$dir/out" 2>&1 || rc=$?
		[ "$rc" = 137 ] && [ $((SECONDS - start)) -lt "$limit" ] || break
		echo "$name: TLC was killed after $((SECONDS - start))s" >&2
	done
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
	# The recall, purge and keepbuf trace specs name the action of each step themselves.
	if [ "$m" = recall ] || [ "$m" = purge ] || [ "$m" = keepbuf ]; then
		sed -n 's/^\/\\ took = "\([A-Za-z][A-Za-z]*\)"$/\1/p' "$dir/out" | sort | uniq -c |
			awk '$2 == "stutter" { print "- line 0", $1; next } { print $2, "line", $1, 0 }' >"$dir/cover"
		return
	fi
	{
		[ "$m" = voters ] || sed -n '/^TPlan ==/,/^TWrites ==/p' "$dir/trace_data.tla" | sed -n '/^TWrites/d;s/^[^"]*"\([a-z]*\)".*/P \1/p'
		steps "$dir/trace_data.tla" | sed -e 's/^[^"]*"\([a-z]*\)".*heard |-> FALSE.*/L \1.lost/;t' -e 's/^[^"]*"\(recoveredlate\)".* v |-> 0,.*/L \1.none/;t' -e 's/^[^"]*"\([a-z]*\)".*/L \1/'
		cat "$dir/out"
	} | awk -v kinds="$(kinds "$m")" '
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
			split(kinds, m)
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

# coverage prints, summed over the passing traces of the arguments, each action taken with its real steps, and the actions of
# each model's Next no trace took, but those scripts/conform-untaken.tsv gives another name.
coverage() {
	local f m c
	for m in $(for f in "$@"; do model "$f"; done | sort -u); do
		scripts/next-actions.py "$m" | sed "s/^/next $m /"
		awk -F'\t' -v m="$m" '$1 == m && $3 != "-" { print "named", m, $2 }' scripts/conform-untaken.tsv
	done >"$tmp/next"
	for f in "$@"; do
		c=$tmp/check/$(basename "$f" .trace)/cover
		[ ! -f "$c" ] || sed "s/^/$(model "$f") /" "$c"
	done | awk '
		$1 == "next" { m[$2] = 1; next_[++n] = $2 " " $3; next }
		$1 == "named" { done[$2 " " $3] = 1; next }
		{ k = $1 " " $2 " " $3; took[k] += $4; stutter[k] += $5; if ($4) { traces[k]++; done[$1 " " $2] = 1 } }
		END {
			for (k in took) print "cover", k, took[k], "real,", stutter[k], "stutter,", traces[k] + 0, "traces"
			for (i = 1; i <= n; i++) if (!(next_[i] in done)) { split(next_[i], a); never[a[1]] = never[a[1]] " " a[2] }
			for (x in m) print x, "never taken:" never[x]
		}
	' "$tmp/next" - | sort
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
	export -f model spec baseline excused kinds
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
	for name in recall-scripted recall-scripted-peers recall-scripted-late-writer recall-scripted-cut-250 recall-scripted-cut-300 recall-scripted-cut-500 recall-scripted-cut-to-cut recall-scripted-cut-past-commit recall-scripted-late-growth recall-scripted-late-times recall-scripted-settle \
		recall-scripted-commit-twice recall-scripted-settle-twice recall-scripted-unanswered-sync recall-scripted-cut-unanswered-sync recall-scripted-sync-beside-commit recall-scripted-sync-beside-truncate; do
		if ! grep -q '^ok' "$tmp/check/$name/line"; then
			echo "FAIL recall plants: no evidence, their baseline fails: $(head -1 "$tmp/check/$name/line")"
			failed=1
			return
		fi
	done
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

# keptplants checks the kept buffers' traces, and that each rule of them taken from the code has its trace rejected at a line.
keptplants() {
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces go test -count=1 ./internal/fsclient -run '^(TestConformScriptedKept|TestKeptPlantsKeepTraces)$'
	each plain "$tmp"/traces/kept-*.trace
	for f in "$tmp"/traces/kept-*.trace; do
		name=$(basename "$f" .trace)
		line=$(tr '\n' ' ' <"$tmp/check/$name/line")
		case $name:$line in
		kept-plant-*": no step for line "*) echo "${name#kept-plant-}: caught, ${line#*"$name: "}" ;;
		kept-plant-*)
			echo "FAIL ${name#kept-plant-}: a plant expected rejected at a line, $line"
			failed=1
			;;
		*:ok*) ;;
		*)
			echo "FAIL kept plants: no evidence, a baseline fails: $line"
			failed=1
			;;
		esac
	done
}

# purgeplants checks the traces of the purge model's runs, and that under each plant of internal/meta's
# registryPlants and runPlants and internal/fsclient's truncatePlants some seed's is rejected at a line. A plant changes few seeds' runs, so one alone may pass.
# With an argument it checks the one trace of each rule of purgeScripts, of internal/fsclient's scriptedTruncPlants
# and of internal/node's late punch instead, which seconds do.
purgeplants() {
	local tests='TestConformPurge.*|TestPurge(Truncate)?PlantsKeepTraces' pkgs='./internal/meta ./internal/fsclient'
	[ -z "${1:-}" ] || { tests='TestConformScriptedPurge.*' pkgs+=' ./internal/node'; }
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces CONFORM_PLANTS=${1:-} GOMEMLIMIT=4GiB go test -count=1 -timeout 60m $pkgs \
		-run "^($tests)\$" -seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}"
	go build -o "$tmp/purgedata" ./tools/purgedata
	each plain "$tmp"/traces/purge-*.trace
	for f in "$tmp"/traces/purge-*.trace; do
		name=$(basename "$f" .trace)
		[ "${name#purge-plant-}" = "$name" ] || continue
		cat "$tmp/check/$name/line"
		grep -q '^ok' "$tmp/check/$name/line" || failed=1
	done
	for plant in $(printf '%s\n' "$tmp"/traces/purge-plant-*.trace | sed 's/.*purge-plant-//;s/-[^-]*\.trace$//' | sort -u); do
		rejected=0 traces=0 first=
		for f in "$tmp"/traces/purge-plant-"$plant"-*.trace; do
			name=$(basename "$f" .trace)
			line=$(tr '\n' ' ' <"$tmp/check/$name/line")
			traces=$((traces + 1))
			case $line in
			"ok   "*) ;;
			*": no step for line "* | *": invariant "*" broken by line "*) rejected=$((rejected + 1)) first=${first:-${line#FAIL }} ;;
			*)
				echo "FAIL purge $plant: $line"
				failed=1
				;;
			esac
		done
		if [ $rejected -eq 0 ]; then
			echo "FAIL purge $plant: rejected on none of $traces seeds, a plant expected rejected"
			failed=1
		else
			echo "purge $plant: caught, rejected on $rejected of $traces seeds, first ${first:0:200}"
		fi
	done
}

if [ "${1:-}" = plants ] && { [ "${2:-}" = lease ] || [ "${2:-}" = recall ] || [ "${2:-}" = purge ] || [ "${2:-}" = kept ]; }; then
	failed=0
	[ "$2" != purge ] || purgeplants scripted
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
	[ "$part" != resend ] || { purgeplants scripted && keptplants; }
	case $part in resend | rest | rest1 | rest2)
		! late || failed=1
		exit $failed
		;;
	esac
	# scripted has a test keep a run's trace, which passes, and its trace under plant $1, which TLC finds a line with no step in.
	scripted() { # plant, test, trace, planted trace
		[ -z "${PLANTS:-}" ] || [[ " $PLANTS " == *" $1 "* ]] || return 0
		rm -f "$tmp"/traces/*
		CONFORM_DIR=$tmp/traces CONFORM_PLANTS=$1 go test -count=1 ./internal/chunkstore -run "^$2\$"
		each plain "$tmp/traces/$3.trace" "$tmp/traces/$4.trace"
		base=$(head -1 "$tmp/check/$3/line") late=$(head -1 "$tmp/check/$4/line")
		if [[ $base != ok* ]]; then
			echo "FAIL $1: no evidence, its baseline fails: $base"
			failed=1
		elif [[ $late != *": no step for line "* ]]; then
			echo "FAIL $1: a plant expected rejected at a line, $late"
			failed=1
		else
			echo "$1: caught, $late"
		fi
	}
	scripted repairLate TestConformScriptedRepair scripted-repair scripted-repair-late
	scripted listImageHolder TestConformScriptedGatedImage scripted-gated-image scripted-gated-image-listed
	for p in listPastRestart writePastRestart sourceUnproven lostHoldsZero; do
		scripted $p TestConformScriptedLostAnswer scripted-$p-base scripted-$p
	done
	scripted sourceUnproven TestConformScriptedLateRefill scripted-late-refill-base scripted-late-refill-unproven
	scripted lateCopyListed TestConformScriptedLateRefill scripted-late-refill-base scripted-late-refill-listed
	for p in imageOverMarker leftOverMarker leftDropBesidePersist; do
		scripted $p TestConformScriptedMarker scripted-$p-base scripted-$p
	done
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -count=1 -timeout 60m ./internal/raftshard -run '^TestVoterPlantsKeepTraces$'
	go build -o "$tmp/votersdata" ./tools/votersdata
	each plain "$tmp"/traces/voters-*.trace
	# The voter plants whose trace TLC rejects at the planted step; the others may pass.
	caught=" campaign-unapplied restart-commit-at-base hard-state-old voter-first eager joint-one-half one-at-a-time delete-on-plan notice-any-index notice-non-member disloyal promote-eager "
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
	keptplants
	purgeplants scripted
	purgeplants
	! late || failed=1
	exit $failed
fi

if [ $# -eq 0 ]; then
	seed=(${SEED:+-seed "$SEED"})
	[ -z "${SEED:-}" ] || FIRST=0
	rm -f "$tmp"/traces/*
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/chunkstore \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}" ${seed[@]+"${seed[@]}"}
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/raftshard \
		-seeds.first "${FIRST:-0}" -seeds "${COUNT:-50}" ${seed[@]+"${seed[@]}"}
	CONFORM_DIR=$tmp/traces go test -run "${RUN:-TestConform}" ./internal/lease -seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}" ${seed[@]+"${seed[@]}"}
	CONFORM_DIR=$tmp/traces go test -run "${RUN:-TestConform}" ./internal/meta -seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}" ${seed[@]+"${seed[@]}"}
	CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/node -seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}" ${seed[@]+"${seed[@]}"}
	# A run of the mounts takes over a second a seed on the M4 Pro, and the three of 300 seeds an hour on the SYS-2 one after another: each
	# of JOBS processes takes a part of the seeds, the first the scripts too.
	parts=$((${COUNT:-10} < ${JOBS:-1} ? ${COUNT:-10} : ${JOBS:-1}))
	[ -z "${SEED:-}" ] || parts=1
	pids=() failed=0
	for ((i = 0; i < parts; i++)); do
		part=(-seeds.shard "$i/$parts")
		[ "$parts" != 1 ] || part=()
		[ "$i" = 0 ] || part+=(-skip '^TestConformSc')
		CONFORM_DIR=$tmp/traces GOMEMLIMIT=4GiB go test -timeout 60m -run "${RUN:-TestConform}" ./internal/fsclient \
			-seeds.first "${FIRST:-0}" -seeds "${COUNT:-10}" ${part[@]+"${part[@]}"} ${seed[@]+"${seed[@]}"} >"$tmp/part$i" 2>&1 &
		pids+=($!)
	done
	for i in "${!pids[@]}"; do
		wait "${pids[i]}" || failed=1
		cat "$tmp/part$i"
	done
	[ "$failed" = 0 ] || exit 1
	set -- "$tmp"/traces/*.trace
fi
go build -o "$tmp/tracedata" ./tools/tracedata
go build -o "$tmp/votersdata" ./tools/votersdata
go build -o "$tmp/leasedata" ./tools/leasedata
go build -o "$tmp/recalldata" ./tools/recalldata
go build -o "$tmp/purgedata" ./tools/purgedata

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
