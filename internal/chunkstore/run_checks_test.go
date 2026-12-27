package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The checks the client run and the primary-change run register for themselves fail when what they watch is broken; the bugs they guard
// against have scripted cases of their own, which call no run. A lock's next holder that starts before the first is fenced breaks both
// checks of the locks' order.
func TestTheRunsChecksOfLocksAndHeldWritesFail(t *testing.T) {
	t.Parallel()
	noFence := func(inv string) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) {
			return breaks(runReadRun(t, seed, true, true, &readPlant{inv: inv, set: func(r *readRun) { r.oldTable, r.noFence = true, true }}), inv)
		}
	}
	primaries := func(inv string, crashLeaving bool, set func(p *replicaPlants)) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) {
			_, err := runPrimaryRun(t, seed, &peerPlant{inv, func(r *primaryRun) { set(&r.c.replicaPlants) }}, crashLeaving)
			return breaks(err, inv)
		}
	}
	for _, c := range []struct {
		inv    string
		n      int
		caught func(seed uint64) (bool, error)
	}{
		{invLockOrder, seeds.For(22, 40), noFence(invLockOrder)},
		{invLockRead, seeds.For(22, 40), noFence(invLockRead)},
		{invOneHeldCopy, seeds.For(48, 200), primaries(invOneHeldCopy, false, func(p *replicaPlants) { p.holdResends = true })},
		{invLeftGated, seeds.For(28, 200), primaries(invLeftGated, true, func(p *replicaPlants) { p.leftNeverSettles = true })},
	} {
		if !seeds.Catch(t, nil, 0, c.n, c.caught) {
			t.Errorf("none of %d seeds broke %q", c.n, c.inv)
		}
	}
}
