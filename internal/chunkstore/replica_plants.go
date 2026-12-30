package chunkstore

// replicaPlants are bugs tests plant in a replica, to show that a check catches each.
type replicaPlants struct {
	// resendNewestFirst sends a member a lost connection's writes again newest first.
	resendNewestFirst bool
	// peerInOldInterval has a restarted primary peer in the interval it led before, asking for none; mergeWhileLacking, with listerOrders, merges a partial-block write on a chunk before the primary holds the version peering kept (sub-block spike M8); mergeOnDropped merges one on a version the primary mapped and peering dropped.
	peerInOldInterval bool
	mergeWhileLacking bool
	mergeOnDropped    bool
	// noRecovery recovers nothing, as a primary without recovery would; coverAtRead picks the
	// blocks a recovery write leaves out when it reads the source rather than when it is ordered
	// (the epoch change model's RecoveryCoversAtRead).
	noRecovery, coverAtRead bool
	// fullNoSource reads no recovery from a member down for a full log, fullOnlyAtDecision none the decision did not count, formerNoSource none from a disk the interval left, formerGatedNoSource none at a former's gated version, formerNewestOnly none from a former that logged a later one (the epoch change model's FullNoSource, FullOnlyAtDecision, FormerNoSource, FormerGatedNoSource, FormerNewestOnly); trustPG takes a request's PG as its client names it, not by its chunk's hash.
	fullNoSource, fullOnlyAtDecision, trustPG, formerNoSource, formerGatedNoSource, formerNewestOnly bool
	// copyPastGrants copies onto a disk into the room the grants outstanding on it were promised,
	// copyBeforeGrants before the grants it holds are as of the interval; grantsUncounted admits a
	// plain write against a member's fill alone, its pool's grants left out; unheardNoSpace refuses for
	// space a write that only the grants of mounts the leader has not heard from make too much.
	copyPastGrants, copyBeforeGrants, grantsUncounted, unheardNoSpace bool
	// neverAsk has a restarted primary ask for no new interval, memberNoAsk a restarted member; sendEpoch has a member accept a
	// write only under the table epoch it was sent in; sameMembers has a member accept a write
	// tagged with an earlier interval whose members' disks are those of its current one;
	// leftNeverSettles keeps the gated versions of a PG the table names this disk in no interval
	// of, and settleLeftEarly drops them once the current interval leaves it out.
	pagePlants
	neverAsk, memberNoAsk bool
	leftNeverSettles      bool
	settleLeftEarly       bool
	// forgetLeftAtActivation has a table name no disk a PG left before its last activated interval, recovered or not.
	forgetLeftAtActivation bool
	sendEpoch              bool
	sameMembers            bool
	// stopPreviousOnly has peering reach only the interval just before its own, and lastActivatedOnly
	// only the last activated one; ownInterval decides
	// each version by the members of its own interval alone; activateEarly activates before every
	// member persisted its list; reportDecided reports an activation once the decision is made;
	// relistNever leaves off the missing list a member that lists a chunk but holds the kept
	// version as its newest, which with the store's clearListed has a later peering clear the
	// entry before recovery did.
	stopPreviousOnly  bool
	lastActivatedOnly bool
	ownInterval       bool
	activateEarly     bool
	reportDecided     bool
	// serveBeforeTable activates an interval before a table records it active.
	serveBeforeTable bool
	relistNever      bool
	// listerVetoes has a member that lists a chunk veto a version it lacks, giveWayUnclean one that lists it or holds a version in part veto none though no up member holds it clean, forgetDoubt one holding it in doubt; doubtReachedOnly drops a version in doubt no reached member holds whole though a member up in its interval was not reached; lostCounts counts a reply answering lost as evidence, gapVouches one that misses a decision its disk persisted (missesDecision), judgedOnArrival one that did not by the table it came under; keepPastMember has a
	// reached member outside the interval veto a version every up member holds; writeOnUnfound
	// orders a write to an unfound chunk; neverUnfound leaves a chunk with no source neither recovering nor unfound;
	// forgetImage lists the primary's copy though it is the kept version's image, listImageHolder another
	// member's; listPastRestart has a member persist a list made from what an earlier run of its store answered,
	// writePastRestart take the writes of an interval it persisted no list of in this run; sourceUnproven reads a
	// recovery's source whatever version it has, sourceOverGap one with a lost record under it; joinAcrossRebuild counts a list persisted across an index rebuild; mapOnDemote
	// maps a demoted primary's gated versions as a member's; imageOverDroppedRecovery takes the
	// primary's copy for its image though the version its last recovery was logged under is dropped; keepBelowHeld keeps a version no member holds whole nor as its image though a later one of its interval rests on it;
	// downHolderKeeps keeps one that a member down holds whole and no up member could serve, though an up one holds a later one that rests on it;
	// heldAboveDoubted has a punch that a metadata restore ended take the place of the version below it;
	// activateWithoutFull counts as persisted a list the member's full log refused.
	listerVetoes, giveWayUnclean, forgetDoubt, doubtReachedOnly, lostCounts, gapVouches, judgedOnArrival bool
	keepPastMember                                                                                       bool
	// keepDoubted keeps a version every up member holds only in doubt though another disk proves it unacknowledged.
	keepDoubted, writeOnUnfound, neverUnfound bool
	// stoodUnheld decides without the members that say what a disk whose node stood still through a metadata restore logged alone.
	stoodUnheld bool
	// heldForEver reports no disk as unable to say what the PG keeps while such a member is silent, so no give-up ends the wait.
	heldForEver bool
	// standsSilent lets an answer given before the disk heard of a metadata restore its node stood still through count.
	standsSilent bool
	// standForgotten takes a refused record of such a restore for one logged.
	standForgotten bool
	giveUpPlants
	unservedPlants
	listPlants
	// lateCopyListed leaves a primary's own recovery copy gated as its interval ends, for the next decision to list again.
	lateCopyListed                                       bool
	forgetImage                                          bool
	listImageHolder                                      bool
	listPastRestart, writePastRestart, joinAcrossRebuild bool
	activateWithoutFull                                  bool
	sourceUnproven, sourceOverGap                        bool
	mapOnDemote                                          bool
	imageOverDroppedRecovery, keepBelowHeld              bool
	downHolderKeeps, heldAboveDoubted                    bool
	// fenceOnArrival refuses an older incarnation's or fenced session's write when it reaches the
	// primary, not when the store orders it; reorderAfterOther keeps a lead's term across intervals
	// another primary led, so its held writes are ordered again; memberNoFence has a member take a
	// replicated write without checking its session; belowFloor and readBelowFloor order a write
	// and serve a read below its floor; readUnsettled serves a read while a version ordered below
	// its floor waits to commit; readAfterFail serves one naming a floor while its interval ends.
	fenceOnArrival                                                          bool
	reorderAfterOther                                                       bool
	memberNoFence, belowFloor, readBelowFloor, readUnsettled, readAfterFail bool
	// admitPastLimit orders a plain write that adds live data past a member's write_limit.
	admitPastLimit bool
	// commitOnOwnLog commits a version once the primary's own log holds it, before its members do;
	// ackOnLoneCopy answers a kept version OK at activation however few copies its chunk has;
	// noDegradedHold orders a client write while an up member other than the primary lacks something of its chunk;
	// writeOnLister holds one only while fewer than min_live members lack nothing of it; listerOrders orders one while
	// the primary's own copy lacks something of it, but a partial-block write while it lacks the kept version, unless mergeWhileLacking too.
	commitOnOwnLog bool
	ackOnLoneCopy  bool
	noDegradedHold bool
	writeOnLister  bool
	listerOrders   bool
	// ackFailedWrite has a member whose disk failed answer OK to the write that failed, as if it
	// had stored it.
	ackFailedWrite bool
	// recoverSelfOnly has the primary recover only its own copies, never a member's;
	// recoverFromListed has a primary that lacks a chunk serve its recovery; clearNoSource clears a
	// list with an empty image when no member can serve the chunk; goneWhileUp refuses one version
	// in 16 at an up member as if its disk had left; readOldDisk has a disk formatted again answer a
	// recovery read for its node's old disk ID from its own, empty image.
	recoverSelfOnly   bool
	recoverFromListed bool
	clearNoSource     bool
	goneWhileUp       bool
	readOldDisk       bool
	// logPastFailed has a member log a chunk's later version of an interval past one it failed;
	// orderPastFailed has a primary go on ordering in an interval a failed version ended, and
	// neverAskOnFail never ask for the next; serveRefused maps the versions it refuses; noDemote leaves
	// the versions of a PG it no longer leads unanswered; serveAfterOther keeps serving across
	// intervals another primary led; noListAbove leaves off the missing list a member that holds a
	// version above the kept one; answerForOldDisk has a disk formatted again answer peering for its
	// old disk ID; currentMinLive judges a past interval by the current min_live.
	logPastFailed    bool
	orderPastFailed  bool
	neverAskOnFail   bool
	serveRefused     bool
	noDemote         bool
	serveAfterOther  bool
	noListAbove      bool
	answerForOldDisk bool
	currentMinLive   bool
	// readBelowMinLive serves reads in an interval with fewer than min_live live members;
	// freshGrantNoCheck grants a lease afresh to a holder that reported an older table; noLeaseCheck
	// serves reads with no lease from the other up members.
	readBelowMinLive  bool
	freshGrantNoCheck bool
	noLeaseCheck      bool
	// noResendTable orders a client write sent again as a new one; resendAtOnce answers one a
	// pending version took with that version at once, before it commits; resendBeforeHolds answers
	// one from the resend table before the holds every write waits on; holdResends holds each copy of a held write.
	noResendTable, holdResends bool
	resendAtOnce               bool
	resendBeforeHolds          bool
}
