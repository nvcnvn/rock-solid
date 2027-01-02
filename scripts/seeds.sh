#!/bin/bash
#   scripts/seeds.sh [test...]
# Runs every seeded test in its list over its seeds, each split across JOBS processes (default: the
# CPUs, at most 4) of GOMEMLIMIT (default 1GiB) and TIMEOUT (default 30m, 0 for none) each. SEEDS
# replaces every test's count and SEEDS_FIRST its first seed; SEEDS_RANGE=k runs seeds k*n to k*n+n-1
# of each test, n its count, so two ranges never share a seed. SEEDS_SCALE=m runs m times each count,
# from the same first seed. Arguments, [PACKAGE:]TEST[=COUNT], keep only the tests named, each of which must be a
# test name in the list, matched whole, of PACKAGE alone with one; COUNT is how many seeds of it run, whatever SEEDS and SEEDS_SCALE say.
# SEEDS_PAST=n has a process that fails at a seed go on after it, until n of its seeds failed, and print how many it left
# unrun then; it needs SEEDS_RANGE or SEEDS_FIRST, as a test's own first seed is not known here.
# SEEDS_SALT=s gives every seed another run (-seeds.salt), UNITS too; unset or 0 keeps each seed's own.
# SHARD=i SHARDS=k (default 0 and 1) run only the i-th of k contiguous parts of each test's seeds, so k
# runs, one per i, run every seed once.
# UNITS, lines of "package test i/k [r | first count]" as scripts/gate-plan.sh --seeds plans them, runs
# instead each unit, the i-th of k contiguous parts of that test's seeds (of range r as SEEDS_RANGE=r has
# them, with r; count seeds from first, with both), in a process of its own, JOBS at a time in the order
# given, so no process waits for another test's slowest part. A unit given a first seed and a count, as
# scripts/seeds-fresh.sh runs the rest of a part (no gate plans one), does not stop the others when it fails, and its FAIL line says "fresh" and ends with
# the replay command, for scripts/seeds-fresh.sh to judge; with FRESH_MAIN, a checkout of main's tip, the seed
# is replayed there at once, and a seed main's tip passes (or runs without failing the test) stops the run as
# a fixed seed's failure does, so a gate fails within minutes of it; a seed main's tip fails too ends its FAIL line
# with ", fails at main's tip too", that replay's output kept in FRESH_MAIN/fresh-<test>-<seed>.log for seeds-fresh.sh.
# With FRESH_MAIN a unit of range r is judged so as well: main passed those seeds once, and may have broken since.
# A failing seed prints its replay command and, for an ops test, its reduced case. Over the list (not
# UNITS) the run stops at the first failing test, or with KEEP_GOING=1 runs every test and fails at
# the end.
set -euo pipefail
cd "$(dirname "$0")/.."

GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
GOMEMLIMIT=${GOMEMLIMIT:-1GiB}
export GOTOOLCHAIN GOMEMLIMIT

# package, test, seeds.
tests="
internal/sim/toy TestTheFixedProtocolKeepsEveryAcknowledgedWrite 10000
internal/sim TestFaultsKeepTheDriverContractAndTheResumedRule 2000
internal/sim TestFileHistoriesKeepCloseToOpen 10000
internal/sim TestTwoRunsOfASeedGiveByteIdenticalTraces 50
internal/core TestPoolIsFirstFit 10000
internal/lease TestNoLeaseOutlastsItsGrant 10000
internal/raftshard TestRaftRunsReplayFromTheirSeed 2000
internal/raftshard TestVoterReplacementRunsReplayFromTheirSeed 2000
internal/raftshard TestAReplacementNeverStallsProposals 2000
internal/raftshard TestAVoterRestartedMidSwapKeepsTheConfigurationItKnewCommitted 2000
internal/raftshard TestCommittedEntriesSurviveCrashesOnTheDiskLog 2000
internal/raftshard TestCommittedEntriesSurviveRoundsFailedForRoom 2000
internal/raftshard TestALeaderRestartedInPlaceFailsOverOnTheLapse 20
internal/meta TestTxnsMatchTheOracle 10000
internal/meta TestReplayedRequestsReturnTheirFirstFinalResult 10000
internal/meta TestResentFSOpsReturnTheirFirstFinalResult 5000
internal/meta TestKeyByteOrderIsLogicalOrder 10000
internal/meta TestReplayInMatchesItsDefinition 10000
internal/meta TestOnceAPurgeSettlesNoChunkOfADeletedInodeRemains 5000
internal/disklog TestEveryAcceptedItemDecodes 2000
internal/disklog TestAnythingSubmitAcceptsDecodes 2000
internal/disklog TestRandomCrashesKeepAcknowledgedRecords 500
internal/disklog TestOracleCatchesReplayPastATornRound 1000
internal/disklog TestQuarantinedSegmentsAreNeverReused 500
internal/disklog TestSlotRoundsKeepTheTraceRules 300
internal/disklog TestRandomCrashesOverChunkSlotsOpen 300
internal/disklog TestDamagedSegmentHeadersNeverLoseARoundUnseen 2000
internal/disklog TestRotAndPowerCutsAreToldApart 500
internal/disklog TestATornAndRottedDiskOpensAtEveryStart 500
internal/disklog TestNoStartBringsBackWhatOneOpenedWithout 500
internal/disklog TestARoundThatAStartOpenedWithoutNeverComesBack 500
internal/disklog TestNoRecordIsOutrankedWithoutAMisread 200
internal/disklog TestPowerCutsWithoutAMisreadNeverStopADisk 200
internal/disklog TestAHeaderNamesTheNewestCheckpointAtEveryStep 200
internal/disklog TestWritesSinceAStartThatMisreadHeadersAreKept 500
internal/disklog TestOneRottedSectorAmongTheLastRecordsIsNeverUnseen 500
internal/disklog TestABitFlipInARecordFailsItsChecksum 20
internal/disklog TestAFailedWriteOrFlushIsFinalForTheOpenLog 20
internal/disklog TestEveryItemIsAcknowledgedOnAFailSlowDisk 10
internal/disklog TestStalledCheckpointBoundsReplay 10
internal/disklog TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule 100
internal/chunkstore TestReplayPastPendingWrites 2000
internal/chunkstore TestRestartsKeepTheHeldWritesOfPGsDecidedApart 400
internal/chunkstore TestARefillIsWholeOrNotThereAndNoChunkReadsAsAnother 400
internal/chunkstore TestP7SplitsAPoolWithWritesInFlight 400
internal/chunkstore TestPeeringOnASlowNodeEndsAfterARestart 40
internal/lsm TestMetamorphic 1000
internal/lsm TestMemtableMatchesModel 12
internal/lsm TestRangeRemovalsMatchModel 60
internal/lsm TestViewsCopyOnWrite 6
internal/chunkstore TestMetamorphic 1000
internal/chunkstore TestCleanerSurvivesCrashes 500
internal/chunkstore TestOverwritesOnASmallDiskKeepTheCleanersInvariants 800
internal/chunkstore TestReadsCompletingOutOfOrderReadWhatWasWritten 1000
internal/chunkstore TestRecoveryAndRebuildEqualLiveIndex 200
internal/chunkstore TestRecoveriesMatchTheCrashOracle 200
internal/chunkstore TestRaftShardsOnTheStoreCheckpointCompactAndRecover 200
internal/chunkstore TestRaftShardsRetainAtMostTheirShare 200
internal/chunkstore TestPoolFiguresHoldTheirBounds 20000
internal/chunkstore/storetest TestFaultsOnTheSimulatedDisk 2000
internal/chunkstore TestPlacementKeepsItsRules 1000
internal/chunkstore TestSubBlockWrites 500
internal/chunkstore TestSubBlockWritesMatchTheByteOracle 500
internal/chunkstore TestReplicatedWritesSurviveFaults 1000
internal/chunkstore TestReplicatedWritesSurviveFaultsOnASmallMemberDisk 20
internal/chunkstore TestReplicatedWritesSurviveFaultsInTwoPools 400
internal/chunkstore TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost 200
internal/chunkstore TestRotAmongFaultsIsRepairedOrTrulyLost 200
internal/chunkstore TestADecisionWhoseSegmentHeaderGoesDropsNoWrite 200
internal/chunkstore TestStickyBadRegionsOnSlotDisksAreRepaired 40
internal/chunkstore TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost 40
internal/chunkstore TestAMemberRestartingPastALostRecordLosesNoWrite 200
internal/chunkstore TestReplayBuildsScenario 500
internal/chunkstore TestPeeringKeepsAcknowledgedWritesAcrossPrimaries 500
internal/chunkstore TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne 500
internal/chunkstore TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWrites 200
internal/chunkstore TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup 120
internal/chunkstore TestPeeringKeepsAcknowledgedWritesInTwoPools 200
internal/chunkstore TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup 300
internal/chunkstore TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite 200
internal/chunkstore TestNoPGServesReadsFromTwoPrimaries 500
internal/chunkstore TestNoFencedSessionsWriteIsApplied 500
internal/chunkstore TestTheProtocolFuzzerKeepsTheChunkServersInvariants 500
internal/chunkstore TestChunkClientsWriteAcrossPrimaryChangesAndAFence 500
internal/chunkstore TestChunkClientsNextHolderOnAnOldTable 300
internal/chunkstore TestNoChunkOfADeletedVolumeOutlivesItsSweep 500
internal/chunkstore TestAClientKeepsItsRequestIDRules 2000
internal/chunkstore TestAMountsWritesLandOnceAcrossSplits 200
internal/chunkstore TestAClientsListsMatchAPlainList 300
internal/chunkstore TestAGivenUpIDIsNeverTakenAcrossFaults 100
internal/chunkstore TestWritesPassTheWriteLimitOnlyWhereAdmitted 200
internal/chunkstore TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup 300
internal/chunkstore TestNoGrantIsRaisedWhileARefillCopies 200
internal/chunkstore TestTheDetectorMarksAFailedDiskDown 500
internal/chunkstore TestAStoppedNodesDiskIsNotMarkedStalled 300
internal/chunkstore TestASlowDiskIsNotMarkedStalled 300
internal/chunkstore TestAClonedDiskIsRefused 30
internal/chunkstore TestGiveUpsUnderFaultsLoseOnlyWhatIsLost 200
internal/chunkstore TestAVersionReportedWholePastLostRecordsIsWhole 200
internal/chunkstore TestAWriteLoggedAgainAndLostInPartIsNotWhole 400
internal/chunkstore TestARefillPastALostRecordHoldsWhatItReports 400
internal/chunkstore TestASlotIsNeverGivenAwayWhileARestartNamesIt 200
internal/chunkstore TestWriteAdmissionHoldsAt90And95PercentFull 4
internal/chunkstore TestNoOrderOfFailuresAfterAHeardRestoreFreesTheChunk 200
internal/chunkstore TestAbsentFreezeE3 50
internal/chunkstore TestADiskCutOffBrieflyRejoinsAfterTheHeal 6
internal/chunkstore TestCrashBetweenRunAndManifest 4
internal/chunkstore TestRangeRemovalsMatchPointRemovals 6
internal/loop/looptest TestSteppedLoopsReplayFromTheirSeed 200
internal/meta TestTheDiskRecordKeepsItsIdentitiesAcrossFailovers 2000
internal/meta TestAVoterHaltedOnALostLogIsReplacedAcrossFailovers 500
internal/meta TestNoPoolIsMadeTooSmallInSilence 1000
internal/loop/looptest TestSteppedResumedComesOncePerStop 2000
internal/loop/looptest TestRoundsKeepTheirRules 400
internal/loop/looptest TestShardsOnTheRoundDriverCheckpointCompactAndRecover 200
internal/loop/looptest TestShardsOnTheRoundDriverRetainAtMostTheirShare 500
internal/loop/looptest TestMetaReplicasOnADeviceCheckpointCompactAndRecover 100
internal/loop/looptest TestMetaReplicasOnADiskThatFillsRecover 200
internal/loop/looptest TestAnyOrderAroundAFailedCheckpointLosesNothing 300
internal/meta TestNoSessionIsFencedWhileItsClientsLeaseRuns 2000
internal/meta TestNoSessionIsFencedWhileLeasedWhenCommitsAreSlow 2000
internal/meta TestOnlyADaemonThatKeepsRestartingIsEvicted 1000
internal/meta TestSessionsHoldWhileDaemonsLeave 2000
internal/meta TestNoGrantedFlushIsRefusedForSpace 1000
internal/meta TestTheFilesystemWorkloadKeepsItsInvariantsAcrossElections 100
internal/meta TestReadsSeeEveryTxnAcknowledgedBeforeThem 2000
internal/meta TestTheProtocolFuzzerKeepsTheMetadataServersInvariants 2000
internal/meta TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen 2000
internal/meta TestAnOrphanIsNeverFreedWhileTheSessionThatMadeItHasItOpen 2000
internal/meta TestNoOwnerEvictsARunningClientWhileTheOldOwnerIsCutOff 2000
internal/meta TestCheckedTxnsDecodeToThemselves 2000
internal/meta TestTheProtocolFuzzerRenewsNoFencedOrEvictedSession 2000
internal/meta TestTheProtocolFuzzerEndsNoGracePeriodWithAStaleTerm 1000
internal/loop/nettest TestSuiteOnTheSimulatedNetwork 100
internal/driver/tcp TestHeldSendsInterleavedKeepOrderAndFreeEveryBuffer 200
internal/driver/tcp TestLoopsThatDialEachOtherAtAnyTimeKeepOrderAndHearEachOther 2000
internal/fsclient TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes 150
internal/fsclient TestTheMountsLapseRunKeepsItsInvariants 150
internal/fsclient TestTheTruncateRunKeepsItsInvariants 150
internal/fsclient TestTheTruncateRunKeepsItsInvariantsRecreatingFiles 40
internal/fsclient TestTheTruncateRunKeepsItsInvariantsWithXattrsAndLinks 50
internal/fsclient TestTheMountsAdoptionRunKeepsItsInvariants 150
internal/fsclient TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack 150
internal/fsclient TestTheMountsAdoptionRunKeepsItsInvariantsCopying 150
internal/fsclient TestTheMountsAdoptionRunMakesEachNameOnce 150
internal/fsclient TestTheMountsAdoptionRunNeverMissesANameOthersSaveOver 150
internal/fsclient TestAMountsHistoriesKeepTheirInvariantsCopying 150
internal/fsclient TestAMountsHistoriesKeepTheirInvariantsWritingBack 150
internal/fsclient TestAMountsHistoriesKeepTheirInvariantsClosingSilently 150
internal/fsclient TestTheTruncateRunKeepsItsInvariantsClosingSilently 150
internal/fsclient TestTheMountsAdoptionRunKeepsItsInvariantsClosingSilently 150
internal/node TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts 300
internal/node TestNodesRunAStoppedLeadersSuccessorMarksNoLiveDiskDown 100
internal/fsclient TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther 150
internal/fsclient TestEveryCallResentAfterARestartAnswersAsItsFirstSendDid 500
internal/fsclient TestALateCopyOfATxnChangesNothing 100
internal/fsclient TestACallOnANameIsDoneOnceInEveryInterleaving 1000
internal/fsclient TestACallOnANameIsDoneOnceWithACopyOfAnUnansweredTxn 1000
internal/fsclient TestACallOnANameIsDoneOnceWithACopyOfAnyTxn 1000
internal/fsclient TestTheLockRunKeepsItsInvariants 2000
internal/fsclient TestTheLockRunWithFailedChangesKeepsItsInvariants 2000
internal/fsclient TestLocksHoldInRandomOrders 10000
internal/fsclient TestTheHandOnRunLosesNoWriteUnderTheLock 2000
internal/fsclient TestLockersRetryingInStepOnTwoNodesGetThrough 1000
internal/fsclient TestTheMixedClientsRunKeepsItsInvariants 50
internal/fsclient TestTheMountsAdoptionRunKeepsItsInvariantsWithKeptBuffers 100
internal/fsclient TestTheMixedClientsRunKeepsItsInvariantsWithKeptBuffers 50
internal/fsclient TestTheTruncateRunKeepsItsInvariantsWithKeptBuffers 50
internal/fsclient TestTheTruncateRunKeepsItsInvariantsWritingBehind 50
internal/fsclient TestTheMountsSizedRunKeepsItsInvariants 30
internal/fsclient TestUndoingADirectCallKeepsBothNodesBytesAndSizes 2000
internal/fsclient TestTheRestartRunReadsNoOldPageUnderTheLock 2000
internal/node TestAuditorQuietOnPassingSeeds 300
internal/node TestAuditorQuietOnAHaltedReplica 150
internal/node TestStatusTellsTheTruthAcrossFaults 40
internal/node TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles 40
internal/node TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume 500
internal/node TestMountsWriteBackUnderTheLeadersGrants 40
internal/node TestTheSwarmRunKeepsItsInvariants 40
internal/node TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom 40
internal/node TestAResumedProcessEndsItsLeaseBeforeItsMountsSession 30
internal/node TestTheFirstOpenAfterACleanStopWaitsForNoSession 20
internal/node TestACleanStopAroundAFaultLosesNothing 200
internal/node TestAStoppedClientProcessResumesWithItsLocksLeft 30
internal/node TestAStoppedStorageProcessResumesEveryLoop 30
internal/node TestARestartedProcessAdoptsOrMountsAnew 10000
internal/node TestADriveThatKeepsFlickeringEndsOutAndLosesNoWrite 20
internal/node TestMaintainedNodeRebootsWithoutARefill 40
internal/node TestARollingUpgradeKeepsTheFormatLevel 40
internal/node TestNodesRunAFencedVoterFirstInANodesListMarksNoLiveDiskDown 4
internal/node TestAMachineThatDiesStopsWritesNoLongerWhenItLedTheControlPlane 100
internal/node TestANodeCutFromTheNewLeaderAloneComesBackOnceTheCutHeals 100
internal/node TestAStopOfTheWholeNetworkMarksNoLiveDiskDown 100
internal/node TestALeaderThatStoodStillMarksNoLiveDiskDown 100
internal/node TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen 40
internal/node TestWritesThatOnlyLoseTheirPrimaryAsThreeOfFiveNodesDie 40
internal/node TestAWriteWaitsOutOneRestartWaitWhenVoterAndStoreRestartTogether 100
cmd/rock-solid TestUpgradeTakesTheNextNodeOnlyWhenHealthy 2000
"

cpus=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN)
jobs=${JOBS:-$((cpus < 4 ? cpus : 4))}

if [ -n "${UNITS:-}" ]; then
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	for pkg in $(awk '{ print $1 }' <<<"$UNITS" | sort -u); do
		go test -c -o "$tmp/${pkg//\//_}.test" "./$pkg"
	done
	# unit PKG TEST PART [RANGE | FIRST COUNT]: one unit, ending every unit on a failure (stop), but exiting 1 for a
	# judged unit's that main's tip fails too or that no FRESH_MAIN judged.
	stop() {
		kill -- -"$PPID" 2>/dev/null
		exit 255
	}
	unit() {
		local n first= fresh= judged= replay rc tag= out=$tmp/${1//\//_}.$2.${3/\//of}.${4:-0} began=$SECONDS
		n=$(awk -v p="$1" -v t="$2" '$1 == p && $2 == t { print $3 }' <<<"$tests")
		[ -n "$n" ] || { echo "FAIL $1 $2: not in seeds.sh's list" >&2; stop; }
		if [ -n "${5:-}" ]; then
			first=$4 n=$5 fresh=" fresh" judged=1
		elif [ -n "${4:-}" ]; then
			first=$(($4 * n)) judged=${FRESH_MAIN:+1}
		fi
		if ! (cd "$1" && exec "$tmp/${1//\//_}.test" -test.run "^$2\$" -test.timeout "${TIMEOUT:-30m}" -seeds "$n" \
			${first:+-seeds.first "$first"} ${SEEDS_SALT:+-seeds.salt "$SEEDS_SALT"} -seeds.shard "$3" >"$out" 2>&1) || grep -q "no tests to run" "$out"; then
			cat "$out"
			replay=$(grep -o -m1 'replay: go test .*' "$out" | cut -c9- || true)
			if [ -n "$judged" ] && [ -n "$replay" ] && [ -n "${FRESH_MAIN:-}" ]; then
				rc=0
				(cd "$FRESH_MAIN" && eval "$replay") </dev/null >"$out.main" 2>&1 || rc=$?
				if [ "$rc" = 0 ] || ! grep -qF -- "--- FAIL: $2" "$out.main"; then
					echo "FAIL $1 $2 over part $3 of $n$fresh seeds from $first, a seed main's tip passes: $replay" >&2
					stop
				fi
				cp "$out.main" "$FRESH_MAIN/fresh-$2-$(grep -oE -- '-seed [0-9]+' <<<"$replay" | cut -d' ' -f2).log"
				tag=", fails at main's tip too"
			fi
			echo "FAIL $1 $2 over part $3 of $n$fresh seeds${first:+ from $first}${judged:+${replay:+: $replay}}$tag" >&2
			[ -n "$judged" ] && [ -n "$replay" ] && exit 1
			stop
		fi
		echo "ok $1 $2: part $3 of $n$fresh seeds${first:+ from $first} in $((SECONDS - began)) s"
	}
	export -f unit stop
	export tmp tests
	start=$SECONDS
	# xargs in a process group of its own (set -m), which stop ends: xargs waits for the running units at a 255
	# (BSD) or leaves them running (GNU), either way minutes after the verdict.
	set -m
	xargs -L 1 -P "$jobs" "$BASH" -c 'unit "$@"' unit < <(grep . <<<"$UNITS")
	echo "$(grep -c . <<<"$UNITS") units in $((SECONDS - start)) s"
	exit 0
fi
shard=${SHARD:-0}
shards=${SHARDS:-1}
part=
[ "$shards" = 1 ] || part="part $shard/$shards of "
only=" ${*:-} "
unknown=0
for name in "$@"; do
	[[ $name != *=* || $name =~ =[1-9][0-9]*$ ]] || { echo "$name: the count after = is a number from 1" >&2; exit 1; }
	name=${name%%=*}
	awk -v t="$name" 'NF == 3 && ($2 == t || $1 ":" $2 == t) { f = 1 } END { exit !f }' <<<"$tests" && continue
	unknown=1
	where=$(grep -rlF --include='*_test.go' "func $name(" internal tools cmd 2>/dev/null | head -1 || true)
	if [[ $name == *" "* ]]; then
		echo "\"$name\" is one argument holding several names: zsh does not split an unquoted \$T, write \${=T}" >&2
	elif [ -n "$where" ]; then
		echo "$name is not in this script's list, which holds the tests that take a seed count; it is a plain test: go test -count=1 -run '^$name\$' ./$(dirname "$where")" >&2
	else
		echo "$name: no such test under internal, tools or cmd" >&2
	fi
done
[ $unknown = 0 ] || exit 1
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
trap 'kill $(jobs -p) 2>/dev/null; exit 130' INT TERM
# named PKG TEST: whether the arguments keep it, setting asked to the count they give it.
named() {
	local a
	asked=
	[ "$only" != "  " ] || return 0
	for a in $only; do
		case ${a%%=*} in "$2" | "$1:$2") ;; *) continue ;; esac
		[[ $a != *=* ]] || asked=${a#*=}
		return 0
	done
	return 1
}
# binary FLAG...: the test's process, ended with the shell that waits for it.
binary() {
	(cd "$pkg" && exec "$bin" -test.run "^$test\$" -test.timeout "${TIMEOUT:-30m}" "$@") &
	child=$!
	wait "$child"
}
# process I: the I-th process of a test, into $tmp/out.I.
process() {
	local part=$((shard * jobs + $1)) parts=$((shards * jobs)) out=$tmp/out.$1 failures=0 lo hi seed child
	trap 'kill "$child" 2>/dev/null; exit 143' TERM
	binary -seeds "$n" ${first:+-seeds.first "$first"} ${SEEDS_SALT:+-seeds.salt "$SEEDS_SALT"} -seeds.shard "$part/$parts" >"$out" 2>&1 && return
	cp "$out" "$out.last"
	lo=$((${first:-0} + n * part / parts)) hi=$((${first:-0} + n * (part + 1) / parts))
	while :; do
		failures=$((failures + 1))
		seed=$(sed -n 's/.*replay: go test .* -seed \([0-9][0-9]*\).*/\1/p' "$out.last" | sort -n | head -1)
		[ -n "$seed" ] || { echo "$pkg $test: process $1 of $jobs failed and named no seed" >>"$out"; return 1; }
		[ -n "${SEEDS_PAST:-}" ] && [ -n "$first" ] || return 1
		# A seed of no part of this process says nothing of where it stopped.
		((seed >= lo && seed < hi)) || seed=$((lo - 1))
		lo=$((seed + 1))
		((lo < hi)) || return 1
		if ((failures >= SEEDS_PAST || seed < first + n * part / parts)); then
			echo "$pkg $test: left $((hi - lo)) of $n seeds unrun after $failures failures" >>"$out"
			return 1
		fi
		! binary -seeds $((hi - lo)) -seeds.first "$lo" ${SEEDS_SALT:+-seeds.salt "$SEEDS_SALT"} >"$out.last" 2>&1 || return 1
		cat "$out.last" >>"$out"
	done
}
total=0
start=$SECONDS
status=0

while read -r pkg test count; do
	[ -n "$pkg" ] || continue
	named "$pkg" "$test" || continue
	bin="$tmp/${pkg//\//_}.test"
	[ -x "$bin" ] || go test -c -o "$bin" "./$pkg"
	n=${SEEDS:-$count}
	first=${SEEDS_FIRST:-}
	[ -z "${SEEDS_RANGE:-}" ] || first=$((SEEDS_RANGE * n))
	n=${asked:-$((n * ${SEEDS_SCALE:-1}))}
	began=$SECONDS
	pids=()
	for ((i = 0; i < jobs; i++)); do
		process "$i" &
		pids+=($!)
	done
	failed=0
	for ((i = 0; i < jobs; i++)); do
		rc=0
		wait "${pids[$i]}" || rc=$?
		if [ $rc != 0 ]; then
			cat "$tmp/out.$i"
			# process ends with 1 when it told what failed; anything else ended it before it could.
			[ $rc = 1 ] || echo "$pkg $test: process $i of $jobs failed and named no seed"
			failed=1
		elif grep -q "no tests to run" "$tmp/out.$i"; then
			failed=2
		fi
	done
	if [ $failed -eq 2 ]; then
		echo "$pkg has no test $test" >&2
	fi
	if [ $failed -ne 0 ]; then
		echo "FAIL $pkg $test over $part$n seeds" >&2
		[ -n "${KEEP_GOING:-}" ] || exit 1
		status=1
		continue
	fi
	echo "ok $pkg $test: $part$n seeds in $((SECONDS - began)) s"
	total=$((total + n))
done <<<"$tests"
if [ "$only" != "  " ] && [ $total -eq 0 ] && [ $status -eq 0 ]; then
	echo "no seeded test named$only" >&2
	exit 1
fi
echo "$part$total seeds in $((SECONDS - start)) s"
exit $status
