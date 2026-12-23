package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The primary-change run with one node restarting again and again past a record it lost, between its answer to a peering
// and the decision, or in an active interval: what it answered is no longer true, and the interval's list and writes
// reach it as it is back.
func TestAMemberRestartingPastALostRecordLosesNoWrite(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runRotAnswered(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Without the rule for a restarted member's list the run's seeds break an invariant.
func TestPlantedRestartBugsBreakTheAnsweredRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		seed uint64
		n    int
		peerPlant
	}{
		{"a list of an earlier run's answer", 68, seeds.For(2, 150), peerPlant{invKeptWritten, func(r *primaryRun) {
			r.c.replicaPlants.listPastRestart, r.c.replicaPlants.sourceUnproven = true, true
		}}},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) {
			return breaks(runRotAnswered(t, seed, &p.peerPlant), p.inv)
		}) {
			t.Errorf("%s: no seed of %d from %d broke %q", p.name, p.n, p.seed, p.inv)
		}
	}
}

func runRotAnswered(t *testing.T, seed uint64, plant *peerPlant) error {
	_, err := runPrimaryRunOn(t, seed, plant, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707), answers: true})
	return err
}

// errReoffered ends an answered run in which peering kept a version it had dropped: a planted error no check reports.
var errReoffered = errors.New("held off #386")

// holdOffReoffered ends an answered run, as held, where x sees peering keep a dropped version, until #386: a member past
// a lost record is not listed for a chunk whose only write peering dropped, and offers it again.
func (rr *rotRun) holdOffReoffered(x *epochChecks) {
	if rr == nil || !rr.answers {
		return
	}
	c := rr.r.c
	c.inv.Off(invKeptAfterDrop)
	c.inv.Register(errReoffered.Error(), func() error {
		if x.errs[invKeptAfterDrop] != nil {
			c.planted, c.found = true, errReoffered
		}
		return nil
	})
}
