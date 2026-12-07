package chunkstore

import (
	"strings"
	"testing"
)

// A recovery write that leaves out the blocks covered when it read its source, not when it was
// ordered (the epoch change model's neg-recovery-covers-at-read), puts a source's block over a
// write ordered in between, and two disks then hold different bytes under one version, at 2 of the
// first 300 seeds on the real control plane. It pairs with writeOnLister, as the hold on a member's
// list keeps any write off a chunk while its recovery runs.
func TestPlantedRecoveryBugBreaksTheFaultRun(t *testing.T) {
	t.Parallel()
	if _, err := runFaultsOn(t, 204, 2, 24, &faultPlant{invOneVersion, func(c *rcluster) { c.replicaPlants.coverAtRead, c.replicaPlants.writeOnLister = true, true }}, false, true); err == nil {
		t.Fatalf("seed 204 kept %q", invOneVersion)
	}
}

// Each planted peering bug breaks its invariant, checked alone, at a seed of the first 300 on the
// real control plane, as the epoch change model's counterexample for it does: a restarted primary
// that never asks for a new interval (neg-restart-no-ask) leaves its PG unactivated (6 of 300); a
// member logging a version out of order (neg-log-out-of-order), here as writes sent again newest
// first after a reconnect, leaves a member mapping other bytes once recovery settles (14 of 300); a
// version decided by its own interval's members after a later interval kept it
// (neg-decide-by-own-interval, 5 of 300) and a primary activating before every member persisted its
// missing list (neg-activate-before-durable, 52 of 300) each drop a write the primary answered; a
// later peering that clears a missing-list entry recovery has not done (neg-peering-clears-missing)
// leaves a member mapping other bytes once recovery settles (20 of 300); a primary that holds a
// write to a chunk it called unfound rather than answering it (neg-write-on-unfound) still holds it
// once the run settles (10 of the first 500); and a primary whose interval a failed version ended that never
// asks for the next (neg-never-ask) still leads it once the run settles (120 of 300). A restarted
// member that never asks (neg-member-no-ask) keeps its replayed writes gated, unmapped, once
// recovery settles at 1 of the stand-in authority's first 500 seeds and none of the real control
// plane's first 300, so it runs on the stand-in.
func TestPlantedPeeringBugsBreakTheFaultRun(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name    string
		seed    uint64
		standIn bool
		faultPlant
	}{
		{"no ask after a restart", 26, false, faultPlant{invActivates, func(c *rcluster) { c.replicaPlants.neverAsk = true }}},
		{"no ask after a member's restart", 410, true, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.memberNoAsk = true }}},
		{"logged out of order", 13, false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.resendNewestFirst = true }}},
		{"decided by its own interval", 50, false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.ownInterval = true }}},
		{"activated before lists are durable", 6, false, faultPlant{invMappedAnswers, func(c *rcluster) { c.replicaPlants.activateEarly = true }}},
		{"missing entry cleared", 24, false, faultPlant{invRecovered, func(c *rcluster) { c.replicaPlants.relistNever, c.storePlants.clearListed = true, true }}},
		{"a write held on an unfound chunk", 102, false, faultPlant{invHeldOrdered, func(c *rcluster) { c.replicaPlants.writeOnUnfound = true }}},
		{"no ask after a failed version", 3, false, faultPlant{invAsks, func(c *rcluster) { c.replicaPlants.neverAskOnFail = true }}},
	} {
		if _, err := runFaultsOn(t, p.seed, 2, 24, &p.faultPlant, false, !p.standIn); err == nil || !strings.Contains(err.Error(), p.inv) {
			t.Errorf("%s at seed %d: %v", p.name, p.seed, err)
		}
	}
}

// Each planted bug breaks its invariant, checked alone, at a seed of the first 500: peering dropping any subset of a chunk's pending versions rather than a suffix (sub-block spike M7, 26 of 500), a partial-block write merged before the primary holds the versions peering kept (M8, 17 of 500), the epoch change model's neg-merge-on-dropped, a partial-block write merged on a version the primary mapped and peering dropped (7 of 500), and neg-edit-keeps-interval, a table that reorders a PG's disks and keeps its interval (3 of 500), a restarted primary peering in its old interval (1 of 500 at min_live 1; none at 2, where the write that reuses a version goes to a chunk a member lists and waits for recovery), a disk formatted again keeping its old disk ID (212 of 500), the epoch change model's neg-compare-table-epochs (441 of 500) and neg-compare-member-lists (310 of 500), which breaks property 3 first: a member that compares member lists logs the old primary's write tagged with an interval its table left; and the model's neg-remove-before-recovered (120 of 500), here a leaving member removed once its PG's interval activates, and neg-accept-old-report (136 of 500), each removing a moved member while its replacement lacks acknowledged writes; and neg-report-before-activate (500 of 500), a primary that reports its interval activated once it decides, before it activates; a primary that recovers only its own copies (462 of 500), whose members, those a drain refilled among them, never reach the copy count; and neg-no-degraded-hold, a write ordered while another up member lists its chunk, here with fewer than min_live clean copies (137 of 500); and neg-lister-orders, a write ordered by a primary that lists its chunk, here with writeOnLister, as the member that lists it too holds the write otherwise, which leaves the chunk unfound with every disk kept (8 of 500 at min_live 1; none at 2, where the count of clean copies holds the write too); and neg-write-on-lister, the rule before #116, a write ordered while another member lists its chunk once min_live members list nothing of it, which does the same (2 of 500 at min_live 1).
func TestPlantedPeeringBugsBreakTheOracle(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name string
		seed uint64
		peerPlant
	}{
		{"acknowledged on a lone copy", 291, peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.ackOnLoneCopy = true }}},
		{"ordered while a member lists the chunk", 0, peerPlant{invAckCopies, func(r *primaryRun) { r.c.replicaPlants.noDegradedHold = true }}},
		{"M7", 169, peerPlant{invKeptWritten, func(r *primaryRun) { r.c.storePlants.settleSubset = true }}},
		{"M8", 25, peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeWhileLacking, r.c.replicaPlants.listerOrders = true, true }}},
		{"recovered from a primary that lacks the chunk", 90, peerPlant{invOneVersion, func(r *primaryRun) { r.c.replicaPlants.recoverFromListed = true }}},
		{"a list cleared with no source", 378, peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.clearNoSource = true }}},
		{"refused as gone while up", 0, peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.goneWhileUp = true }}},
		{"merged on a dropped version", 0, peerPlant{invKeptWritten, func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped = true }}},
		{"edit keeps its interval", 152, peerPlant{invOneVersion, func(r *primaryRun) { r.a.plant.editKeepsInterval = true }}},
		{"old disk ID kept", 2, peerPlant{invDiskIDs, func(r *primaryRun) { r.a.keepID = true }}},
		{"a new disk answers for its old ID", 2, peerPlant{invAckedKept, func(r *primaryRun) { r.c.replicaPlants.answerForOldDisk = true }}},
		{"accepted only in the send epoch", 0, peerPlant{invSameInterval, func(r *primaryRun) { r.c.replicaPlants.sendEpoch = true }}},
		{"member lists compared", 1, peerPlant{invLateLog, func(r *primaryRun) { r.c.replicaPlants.sameMembers = true }}},
		{"removed before recovered", 3, peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.removeOnActivation = true }}},
		{"old recovered report", 3, peerPlant{invRemoval, func(r *primaryRun) { r.a.plant.oldReport = true }}},
		{"activation reported once decided", 0, peerPlant{invActivations, func(r *primaryRun) { r.c.replicaPlants.reportDecided = true }}},
		{"members never recovered", 0, peerPlant{invRecovered, func(r *primaryRun) { r.c.replicaPlants.recoverSelfOnly = true }}},
	} {
		if err := runPrimaries(t, p.seed, &p.peerPlant); err == nil || !strings.Contains(err.Error(), p.inv) {
			t.Errorf("%s at seed %d: %v", p.name, p.seed, err)
		}
	}
	if _, err := runPrimaryRunAt(t, 258, &peerPlant{invOneVersion, func(r *primaryRun) { r.c.replicaPlants.peerInOldInterval = true }}, false, 1); err == nil || !strings.Contains(err.Error(), invOneVersion) {
		t.Errorf("restart in the old interval at min_live 1, seed 258: %v", err)
	}
	if _, err := runPrimaryRunAt(t, 24, &peerPlant{invHasSource, func(r *primaryRun) { r.c.replicaPlants.listerOrders, r.c.replicaPlants.writeOnLister = true, true }}, false, 1); err == nil || !strings.Contains(err.Error(), invHasSource) {
		t.Errorf("a write ordered by a primary that lists its chunk, beside a member that does, at min_live 1, seed 24: %v", err)
	}
	if _, err := runPrimaryRunAt(t, 24, &peerPlant{invHasSource, func(r *primaryRun) { r.c.replicaPlants.writeOnLister = true }}, false, 1); err == nil || !strings.Contains(err.Error(), invHasSource) {
		t.Errorf("a write ordered while a member lists its chunk at min_live 1, seed 24: %v", err)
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

// The seeds the min_live 1 rows plant at, 24 and 258, keep every invariant with no plant, so each row
// fails only through its plant.
func TestThePlantedMinLiveOneSeedsAreCleanWithoutTheirPlants(t *testing.T) {
	t.Parallel()
	for _, seed := range []uint64{24, 258} {
		if _, err := runPrimaryRunAt(t, seed, nil, false, 1); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}
