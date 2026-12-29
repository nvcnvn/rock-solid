package chunkstore

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Each planted peering bug breaks its invariant, checked alone, at a seed: a member logging a version out of
// order (neg-log-out-of-order), here as writes sent again newest first after a reconnect, leaves a
// member mapping other bytes once recovery settles; a primary activating before every
// member persisted its missing list (neg-activate-before-durable) drops a write it answered; a primary whose interval a failed version ended that never asks for the next (neg-never-ask)
// still leads it once the run settles; a member whose disk failed answering OK to the write that failed
// acknowledges a version it does not hold; and a primary that never recovers leaves lists, and the writes held on
// them, once the run settles. A restarted primary that never asks for a new interval (neg-restart-no-ask) leaves its PG
// unactivated, at seeds of the stand-in authority, which reaches that case more often than the real control plane.
//
// Bugs too rare in this run to scan for are scripted instead: a version decided by its own interval's members
// (TestPlantedPeeringBugsBreakTheirTraces), a member that never asks (TestAMemberThatNeverAsksKeepsItsReplayedWritesGated), a write held on an unfound chunk
// (TestWriteOnUnfoundHoldsAWriteForEver), and a recovery that covers what its read covered
// (TestRecoveryLeavesOutTheBlocksTheIntervalsWritesCover).
func TestPlantedPeeringBugsBreakTheFaultRun(t *testing.T) {
	t.Parallel()
	noRecovery := func(c *rcluster) { c.replicaPlants.noRecovery = true }
	halfAnswers := func(c *rcluster) { c.replicaPlants.halfAnswers = true }
	for _, p := range []struct {
		name    string
		seed    uint64
		n       int
		standIn bool
		faultPlant
	}{
		{"no ask after a restart", 0, seeds.For(5, 24), true, faultPlant{invActivates, func(c *rcluster) { c.replicaPlants.neverAsk = true }}},
		{"logged out of order", 13, seeds.For(7, 150), false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.resendNewestFirst = true }}},
		{"activated before lists are durable", 12, seeds.For(56, 150), false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.activateEarly, c.replicaPlants.serveBeforeTable = true, true }}},
		{"lists never recovered", 0, seeds.For(31, 40), false, faultPlant{invRecovered, noRecovery}},
		{"writes held on lists never recovered", 0, seeds.For(18, 40), false, faultPlant{invHeldOrdered, noRecovery}},
		{"no ask after a failed version", 4, seeds.For(35, 150), false, faultPlant{invAsks, func(c *rcluster) { c.replicaPlants.neverAskOnFail = true }}},
		{"half an answer taken for whole", 0, seeds.For(62, 150), false, faultPlant{invWholePages, halfAnswers}},
		{"half an answer copied to another member", 0, seeds.For(9, 24), false, faultPlant{invOneVersion, halfAnswers}},
		{"a failed write answered OK", 1, seeds.For(48, 150), false, faultPlant{invAckedWhole, func(c *rcluster) { c.replicaPlants.ackFailedWrite = true }}},
	} {
		if !seeds.Catch(t, nil, p.seed, p.n, func(seed uint64) (bool, error) {
			_, err := runFaultsOn(t, seed, 2, 24, &p.faultPlant, false, !p.standIn, true)
			return breaks(err, p.inv)
		}) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
}

// Each planted bug breaks its invariant, checked alone, at a seed: peering dropping any subset of a
// chunk's pending versions rather than a suffix (sub-block spike M7); the epoch change model's
// neg-merge-on-dropped, a partial-block write merged on a version the primary mapped and peering
// dropped; a disk formatted again keeping its old disk ID; neg-compare-table-epochs and
// neg-compare-member-lists, which breaks property 3 first: a member that compares member lists logs the
// old primary's write tagged with an interval its table left; neg-remove-before-recovered, here a leaving
// member removed once its PG's interval activates, and neg-accept-old-report, each removing a moved
// member while its replacement lacks acknowledged writes; neg-report-before-activate, a primary
// that reports its interval activated once it decides, before it activates; a primary that recovers
// only its own copies, whose members, those a drain refilled among them, never reach the copy count;
// and neg-no-degraded-hold, a write ordered while another up member lists its chunk, here with fewer
// than min_live clean copies. A recovery from a primary that lacks the chunk needs sourceUnproven too, as the check of the
// version a recovery read returns stops it.
//
// Bugs too rare in this run to scan for are scripted in TestPlantedPeeringBugsBreakTheirTraces, and an edit that keeps its
// interval in TestIntervalsRaisedByTableChanges.
func TestPlantedPeeringBugsBreakTheOracle(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		peerPlant
	}{
		{"ordered while a member lists the chunk", 9, seeds.For(51, 150), peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.noDegradedHold = true }}},
		{"M7", 79, seeds.For(15, 150), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.storePlants.settleSubset = true }}},
		{"recovered from a primary that lacks the chunk", 58, seeds.For(32, 1000), peerPlant{invOneVersion, func(r *primaryRun) {
			r.c.replicaPlants.recoverFromListed, r.c.replicaPlants.sourceUnproven = true, true
		}}},
		{"refused as gone while up", 0, seeds.For(150, 150), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.goneWhileUp = true }}},
		{"merged on a dropped version", 92, seeds.For(8, 150), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped, r.c.replicaPlants.listerOrders = true, true }}},
		{"old disk ID kept", 2, seeds.For(86, 150), peerPlant{invDiskIDs, func(r *primaryRun) { r.a.keepID = true }}},
		{"a new disk answers for its old ID", 2, seeds.For(39, 150), peerPlant{invAckedKept, func(r *primaryRun) { r.c.replicaPlants.answerForOldDisk, r.c.replicaPlants.gapVouches = true, true }}},
		{"accepted only in the send epoch", 0, seeds.For(145, 150), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.sendEpoch = true }}},
		{"member lists compared", 1, seeds.For(100, 150), peerPlant{invLateLog, func(r *primaryRun) { r.c.replicaPlants.sameMembers = true }}},
		{"removed before recovered", 3, seeds.For(52, 150), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.removeOnActivation = true }}},
		{"old recovered report", 3, seeds.For(63, 150), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.oldReport = true }}},
		{"activation reported once decided", 0, seeds.For(150, 150), peerPlant{invActivations, func(r *primaryRun) { r.c.replicaPlants.reportDecided = true }}},
		{"served before a table records it", 0, seeds.For(150, 150), peerPlant{invRecordedFirst, func(r *primaryRun) { r.c.replicaPlants.serveBeforeTable = true }}},
		{"half an answer taken for whole", 0, seeds.For(78, 150), peerPlant{invWholePages, func(r *primaryRun) { r.c.replicaPlants.halfAnswers = true }}},
		{"members never recovered", 1, seeds.For(140, 150), peerPlant{invRecovered, func(r *primaryRun) { r.c.replicaPlants.recoverSelfOnly = true }}},
	} {
		if !seeds.Catch(t, nil, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(runPrimaries(t, seed, &p.peerPlant), p.inv) }) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
	if err := fullParkRun(t, func(a *authority) { a.plant.swapFull = true }, false); err == nil || !strings.Contains(err.Error(), invStranded) {
		t.Errorf("a full member swapped out: %v", err)
	}
	if err := fullUnpairedRun(t, func(a *authority) { a.plant.parkUnpaired = true }); err == nil || !strings.Contains(err.Error(), invRemoval) {
		t.Errorf("full members parked with no member added: %v", err)
	}
	soleHolder := func(a *authority) { a.plant.refillSoleHolder = true }
	if err := lastSourceRun(t, soleHolder, false, ""); err == nil || !strings.Contains(err.Error(), invStranded) {
		t.Errorf("a refill that deletes a member merely down: %v", err)
	}
	if err := staySourceRun(t, soleHolder, ""); err == nil || !strings.Contains(err.Error(), invStranded) {
		t.Errorf("a Stay that deletes a member merely down: %v", err)
	}
}

// plantBudget is the seeds each plant test's scans may run past their first seeds, a test's own as
// the tests run in parallel: a change hiding every plant costs the package about 15 minutes on a
// hosted runner.
const plantBudget = 100

// breaks reports whether err, a run's, is a failure of invariant inv, and err.
func breaks(err error, inv string) (bool, error) {
	return err != nil && strings.Contains(err.Error(), inv), err
}

// Property 19 checked alone, as a plant that must break it checks it, holds on runs where it holds with every check on:
// the primary of each interval and each activated decision, which its exemption of a primary reads, are noted for it
// too, not only by the activations check that Only turns off.
func TestPropertyNineteenAloneHoldsWhereEveryCheckHolds(t *testing.T) {
	t.Parallel()
	alone := peerPlant{invHasSource, func(*primaryRun) {}}
	for _, minLive := range []int{1, 2} {
		for _, seed := range []uint64{37, 112, 205} {
			if _, err := runPrimaryRunAt(t, seed, &alone, false, minLive); err != nil {
				t.Errorf("seed %d at min_live %d: %v", seed, minLive, err)
			}
		}
	}
}
