package chunkstore

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A recovery write that leaves out the blocks covered when it read its source, not when it was
// ordered (the epoch change model's neg-recovery-covers-at-read), puts a source's block over a
// write ordered in between, and two disks then hold different bytes under one version, checked
// alone, at a seed on the real control plane. It pairs with writeOnLister, as the hold on a member's
// list keeps any write off a chunk while its recovery runs.
func TestPlantedRecoveryBugBreaksTheFaultRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(2, 99); !seeds.Catch(t, &budget, 7, n, func(seed uint64) (bool, error) {
		_, err := runFaultsOn(t, seed, 2, 24, &faultPlant{invOneVersion, func(c *rcluster) { c.replicaPlants.coverAtRead, c.replicaPlants.writeOnLister = true, true }}, false, true, true)
		return breaks(err, invOneVersion)
	}) {
		t.Fatalf("%d seeds from 7 kept %q", n, invOneVersion)
	}
}

// Each planted peering bug breaks its invariant, checked alone, at a seed on the real control plane,
// as the epoch change model's counterexample for it does: a restarted primary that never asks for
// a new interval (neg-restart-no-ask) leaves its PG unactivated; a member logging a version out of
// order (neg-log-out-of-order), here as writes sent again newest first after a reconnect, leaves a
// member mapping other bytes once recovery settles; a version decided by its own interval's members
// after a later interval kept it (neg-decide-by-own-interval) and a primary activating before every
// member persisted its missing list (neg-activate-before-durable) each drop a write the primary
// answered; a primary that holds a write to a chunk it called unfound rather than answering it
// (neg-write-on-unfound) still holds it once the run settles; and a primary whose interval a failed
// version ended that never asks for the next (neg-never-ask) still leads it once the run settles; and a member whose
// disk failed answering OK to the write that failed acknowledges a version it does not hold. A restarted member
// that never asks (neg-member-no-ask) keeps its replayed writes gated, unmapped, once recovery
// settles, at a seed of the stand-in authority, which reaches that case far more often than the
// real control plane.
func TestPlantedPeeringBugsBreakTheFaultRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name    string
		seed    uint64
		n       int
		standIn bool
		faultPlant
	}{
		{"no ask after a restart", 26, seeds.For(1, 99), false, faultPlant{invActivates, func(c *rcluster) { c.replicaPlants.neverAsk = true }}},
		{"no ask after a member's restart", 605, seeds.For(8, 2000), true, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.memberNoAsk = true }}},
		{"logged out of order", 13, seeds.For(2, 99), false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.resendNewestFirst = true }}},
		{"decided by its own interval", 50, seeds.For(2, 99), false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.ownInterval = true }}},
		{"activated before lists are durable", 12, seeds.For(28, 99), false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.activateEarly = true }}},
		{"a write held on an unfound chunk", 151, seeds.For(15, 2000), false, faultPlant{invHeldOrdered, func(c *rcluster) { c.replicaPlants.writeOnUnfound = true }}},
		{"no ask after a failed version", 4, seeds.For(22, 100), false, faultPlant{invAsks, func(c *rcluster) { c.replicaPlants.neverAskOnFail = true }}},
		{"half an answer taken for whole", 0, seeds.For(43, 100), false, faultPlant{invWholePages, func(c *rcluster) { c.replicaPlants.halfAnswers = true }}},
		{"a failed write answered OK", 1, seeds.For(28, 100), false, faultPlant{invAckedWhole, func(c *rcluster) { c.replicaPlants.ackFailedWrite = true }}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			_, err := runFaultsOn(t, seed, 2, 24, &p.faultPlant, false, !p.standIn, true)
			return breaks(err, p.inv)
		}) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
}

// Each planted bug breaks its invariant, checked alone, at a seed: peering dropping any subset of a
// chunk's pending versions rather than a suffix (sub-block spike M7), a partial-block write merged
// before the primary holds the versions peering kept (M8), the epoch change model's
// neg-merge-on-dropped, a partial-block write merged on a version the primary mapped and peering
// dropped, and neg-edit-keeps-interval, a table that reorders a PG's disks and keeps its interval, a
// restarted primary peering in its old interval (at min_live 1: at 2, the write that reuses a
// version goes to a chunk a member lists and waits for recovery), a disk formatted again keeping its
// old disk ID, the epoch change model's neg-compare-table-epochs and neg-compare-member-lists, which
// breaks property 3 first: a member that compares member lists logs the old primary's write tagged
// with an interval its table left; and the model's neg-remove-before-recovered, here a leaving
// member removed once its PG's interval activates, and neg-accept-old-report, each removing a moved
// member while its replacement lacks acknowledged writes; and neg-report-before-activate, a primary
// that reports its interval activated once it decides, before it activates; a primary that recovers
// only its own copies, whose members, those a drain refilled among them, never reach the copy count;
// and neg-no-degraded-hold, a write ordered while another up member lists its chunk, here with fewer
// than min_live clean copies. A recovery from a primary that lacks the chunk needs sourceUnproven too, as the check of the
// version a recovery read returns stops it.
func TestPlantedPeeringBugsBreakTheOracle(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		peerPlant
	}{
		{"ordered while a member lists the chunk", 9, seeds.For(23, 99), peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.noDegradedHold = true }}},
		{"M7", 79, seeds.For(10, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.storePlants.settleSubset = true }}},
		{"M8", 16, seeds.For(2, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeWhileLacking, r.c.replicaPlants.listerOrders = true, true }}},
		{"recovered from a primary that lacks the chunk", 58, seeds.For(1, 99), peerPlant{invOneVersion, func(r *primaryRun) {
			r.c.replicaPlants.recoverFromListed, r.c.replicaPlants.sourceUnproven = true, true
		}}},
		{"a list cleared with no source", 735, seeds.For(7, 2000), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.clearNoSource = true }}},
		{"refused as gone while up", 0, seeds.For(99, 99), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.goneWhileUp = true }}},
		{"merged on a dropped version", 92, seeds.For(3, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped, r.c.replicaPlants.listerOrders = true, true }}},
		{"edit keeps its interval", 1256, seeds.For(12, 1160), peerPlant{invOneVersion, func(r *primaryRun) { r.a.plant.editKeepsInterval = true }}},
		{"old disk ID kept", 2, seeds.For(45, 99), peerPlant{invDiskIDs, func(r *primaryRun) { r.a.keepID = true }}},
		{"a new disk answers for its old ID", 2, seeds.For(17, 99), peerPlant{invAckedKept, func(r *primaryRun) { r.c.replicaPlants.answerForOldDisk = true }}},
		{"accepted only in the send epoch", 0, seeds.For(88, 99), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.sendEpoch = true }}},
		{"member lists compared", 1, seeds.For(56, 99), peerPlant{invLateLog, func(r *primaryRun) { r.c.replicaPlants.sameMembers = true }}},
		{"removed before recovered", 3, seeds.For(27, 99), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.removeOnActivation = true }}},
		{"old recovered report", 3, seeds.For(29, 99), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.oldReport = true }}},
		{"activation reported once decided", 0, seeds.For(99, 99), peerPlant{invActivations, func(r *primaryRun) { r.c.replicaPlants.reportDecided = true }}},
		{"half an answer taken for whole", 0, seeds.For(50, 99), peerPlant{invWholePages, func(r *primaryRun) { r.c.replicaPlants.halfAnswers = true }}},
		{"members never recovered", 1, seeds.For(95, 99), peerPlant{invRecovered, func(r *primaryRun) { r.c.replicaPlants.recoverSelfOnly = true }}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(runPrimaries(t, seed, &p.peerPlant), p.inv) }) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		peerPlant
	}{
		{"restart in the old interval", 92, seeds.For(1, 99), peerPlant{invOneVersion, func(r *primaryRun) { r.c.replicaPlants.peerInOldInterval = true }}},
	} {
		// The seed that catches the plant must run clean without it, so the row fails through the plant.
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			_, err := runPrimaryRunAt(t, seed, &p.peerPlant, false, 1)
			if ok, err := breaks(err, p.inv); !ok {
				return false, err
			}
			if _, err := runPrimaryRunAt(t, seed, nil, false, 1); err != nil {
				t.Errorf("%s at min_live 1: seed %d, which catches the plant, fails without it: %v", p.name, seed, err)
			}
			return true, nil
		}) {
			t.Errorf("%s at min_live 1: no seed of %d from %d clean without its plant broke %q", p.name, p.n, p.seed, p.inv)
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
