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
	if n := seeds.For(2, 99); !seeds.Catch(t, &budget, 208, n, func(seed uint64) (bool, error) {
		_, err := runFaultsOn(t, seed, 2, 24, &faultPlant{invOneVersion, func(c *rcluster) { c.replicaPlants.coverAtRead, c.replicaPlants.writeOnLister = true, true }}, false, true, true)
		return breaks(err, invOneVersion)
	}) {
		t.Fatalf("%d seeds from 208 kept %q", n, invOneVersion)
	}
}

// Each planted peering bug breaks its invariant, checked alone, at a seed on the real control plane,
// as the epoch change model's counterexample for it does: a restarted primary that never asks for
// a new interval (neg-restart-no-ask) leaves its PG unactivated; a member logging a version out of
// order (neg-log-out-of-order), here as writes sent again newest first after a reconnect, leaves a
// member mapping other bytes once recovery settles; a version decided by its own interval's members
// after a later interval kept it (neg-decide-by-own-interval) and a primary activating before every
// member persisted its missing list (neg-activate-before-durable) each drop a write the primary
// answered; a later peering that clears a missing-list entry recovery has not done (its negative
// retired, see scripts/model-rules.tsv) leaves a member mapping other bytes once recovery settles; a primary
// that holds a write to a chunk it called unfound rather than answering it (neg-write-on-unfound)
// still holds it once the run settles; and a primary whose interval a failed version ended that
// never asks for the next (neg-never-ask) still leads it once the run settles. A restarted member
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
		{"no ask after a member's restart", 357, seeds.For(1, 100), true, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.memberNoAsk = true }}},
		{"logged out of order", 13, seeds.For(2, 99), false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.resendNewestFirst = true }}},
		{"decided by its own interval", 50, seeds.For(2, 99), false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.ownInterval = true }}},
		{"activated before lists are durable", 5, seeds.For(28, 99), false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.activateEarly = true }}},
		{"missing entry cleared", 2, seeds.For(3, 99), false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.relistNever, c.storePlants.clearListed = true, true }}},
		{"a write held on an unfound chunk", 9, seeds.For(5, 99), false, faultPlant{invHeldOrdered, func(c *rcluster) { c.replicaPlants.writeOnUnfound = true }}},
		{"no ask after a failed version", 3, seeds.For(43, 99), false, faultPlant{invAsks, func(c *rcluster) { c.replicaPlants.neverAskOnFail = true }}},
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
// than min_live clean copies; and neg-lister-orders, a write ordered by a primary that lists its
// chunk, here with writeOnLister, as the member that lists it too holds the write otherwise, which
// leaves the chunk unfound with every disk kept (at min_live 1: at 2, the count of clean copies holds
// the write too); and neg-write-on-lister, the rule before #116, a write ordered while another member
// lists its chunk once min_live members list nothing of it, which does the same (at min_live 1).
func TestPlantedPeeringBugsBreakTheOracle(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		peerPlant
	}{
		{"acknowledged on a lone copy", 291, seeds.For(7, 99), peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.ackOnLoneCopy = true }}},
		{"ordered while a member lists the chunk", 3, seeds.For(23, 99), peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.noDegradedHold = true }}},
		{"M7", 35, seeds.For(10, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.storePlants.settleSubset = true }}},
		{"M8", 8, seeds.For(2, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeWhileLacking, r.c.replicaPlants.listerOrders = true, true }}},
		{"recovered from a primary that lacks the chunk", 221, seeds.For(1, 99), peerPlant{invOneVersion, func(r *primaryRun) { r.c.replicaPlants.recoverFromListed = true }}},
		{"a list cleared with no source", 122, seeds.For(5, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.clearNoSource = true }}},
		{"refused as gone while up", 0, seeds.For(99, 99), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.goneWhileUp = true }}},
		{"merged on a dropped version", 8, seeds.For(3, 99), peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped = true }}},
		{"edit keeps its interval", 562, seeds.For(1, 100), peerPlant{invOneVersion, func(r *primaryRun) { r.a.plant.editKeepsInterval = true }}},
		{"old disk ID kept", 2, seeds.For(45, 99), peerPlant{invDiskIDs, func(r *primaryRun) { r.a.keepID = true }}},
		{"a new disk answers for its old ID", 2, seeds.For(17, 99), peerPlant{invAckedKept, func(r *primaryRun) { r.c.replicaPlants.answerForOldDisk = true }}},
		{"accepted only in the send epoch", 0, seeds.For(88, 99), peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.sendEpoch = true }}},
		{"member lists compared", 1, seeds.For(56, 99), peerPlant{invLateLog, func(r *primaryRun) { r.c.replicaPlants.sameMembers = true }}},
		{"removed before recovered", 3, seeds.For(27, 99), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.removeOnActivation = true }}},
		{"old recovered report", 3, seeds.For(29, 99), peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.oldReport = true }}},
		{"activation reported once decided", 0, seeds.For(99, 99), peerPlant{invActivations, func(r *primaryRun) { r.c.replicaPlants.reportDecided = true }}},
		{"members never recovered", 0, seeds.For(95, 99), peerPlant{invRecovered, func(r *primaryRun) { r.c.replicaPlants.recoverSelfOnly = true }}},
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
		{"restart in the old interval", 58, seeds.For(1, 99), peerPlant{invOneVersion, func(r *primaryRun) { r.c.replicaPlants.peerInOldInterval = true }}},
		{"a write ordered by a primary that lists its chunk, beside a member that does", 62, seeds.For(3, 99), peerPlant{invHasSource, func(r *primaryRun) { r.c.replicaPlants.listerOrders, r.c.replicaPlants.writeOnLister = true, true }}},
		{"a write ordered while a member lists its chunk", 184, seeds.For(2, 99), peerPlant{invHasSource, func(r *primaryRun) { r.c.replicaPlants.writeOnLister = true }}},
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
