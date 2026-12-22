package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// secondPG is the PG of the second pool that holds the chunks a run writes to pg0 of the first: a
// chunk of the first of four PGs is in the first of two, and of one.
var secondPG = core.PGID{Pool: otherPool, Index: 0}

// otherPGs is the second pool's PGs in seed: 1, 2 or 4.
func otherPGs(seed uint64) uint32 { return 1 << (seed % 3) }

// pg is the PG of the pool f checks.
func (f *faultRun) pg() core.PGID {
	if f.second {
		return secondPG
	}
	return pg0
}

// addPool gives f a second pool to check: the same chunk IDs, written by clients of their own, held to the same
// invariants. The faults stay the first pool's, and hit the disks of both.
func (f *faultRun) addPool(seed uint64) {
	f.other = &faultRun{a: f.a, t: f.t, c: f.c, second: true, rng: core.NewRand(seed ^ 0x2b001), chunks: f.chunks, flips: f.flips, errs: f.errs,
		ops: map[core.RequestID]faultOp{}, replied: map[core.RequestID]int{}, sent: map[[2]uint64]Update{},
		version: map[core.RequestID]uint64{}, kept: map[uint32][]keptChunk{}, to: map[core.RequestID]int{},
		lost: map[core.RequestID]bool{}, images: map[[2]uint64][]byte{}}
}

// each calls do with the check of each pool.
func (f *faultRun) each(do func(*faultRun)) {
	do(f)
	if f.other != nil {
		f.other.gone = f.gone
		do(f.other)
	}
}

// both is the first error check finds in the pools.
func (f *faultRun) both(check func(*faultRun) error) (err error) {
	f.each(func(f *faultRun) {
		if err == nil {
			if err = check(f); err != nil && f.second {
				err = fmt.Errorf("the second pool: %w", err)
			}
		}
	})
	return err
}

func (f *faultRun) allRecovered() bool {
	return f.recovered() && (f.other == nil || f.other.recovered())
}

// clients adds n clients of f's pool, each to send writes updates.
func (f *faultRun) clients(n, writes int) (fcs []*faultClient) {
	for range n {
		fc := &faultClient{f: f, rng: f.rng.Fork(), left: writes, pipe: 1 + int(f.rng.Below(8))}
		fcs = append(fcs, fc)
		f.c.addClient(fc)
	}
	return fcs
}

// loses notes the requests to node n not yet answered as lost.
func (f *faultRun) loses(n int) {
	for id, to := range f.to {
		if _, ok := f.c.cl.replies[id]; !ok && to == n {
			f.lost[id] = true
		}
	}
}

// answeredAll checks at the run's end that each request was answered once or lost, and reads the chunks back.
func (f *faultRun) answeredAll(x *chunkHist, planted bool) {
	c := f.c
	for id := core.RequestID(1); id <= c.nextID; id++ {
		if _, ok := f.ops[id]; ok && f.replied[id] != 1 && !(f.replied[id] == 0 && f.lost[id]) {
			f.fail(invOneReply, fmt.Errorf("request %d answered %d times", id, f.replied[id]))
		}
	}
	for _, ch := range x.readBack(f.pg().Pool, 2*faultSpan, f.chunks[:]...) {
		if i := c.reps[f.p()].lead(f.pg()); !f.rotted(f.p()) && (i < 0 || !f.unreadable(i, ch)) && !planted {
			f.t.Fatalf("no read back of %v of %v answered, though the primary's bits are whole and a source holds it unrotted", ch, f.pg())
		}
	}
	f.dirty, f.ended = true, true
}

// TestReplicatedWritesSurviveFaults with a second pool of 1, 2 or 4 PGs on the same three disks, its clients writing
// the same chunk IDs: every invariant of the run holds in each pool, whatever the other wrote under the same ID and
// version.
func TestReplicatedWritesSurviveFaultsInTwoPools(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if _, err := runFaultsWith(t, seed, 2, 24, nil, sharedDisks, true, nil, true); err != nil {
			t.Fatal(err)
		}
	})
}

// Planted, a store that looks up which versions of a chunk it holds without the chunk's pool, under the first pool's
// ID, has a member answer OK to a write of the second it never stored, once the first pool holds that version of the
// same chunk ID. Each run's two-pool mode catches it, and neither run of one pool can.
func TestPlantedPoollessLookupBreaksTheTwoPoolRuns(t *testing.T) {
	t.Parallel()
	heldPool := func(c *rcluster) {
		c.storePlants.heldPool = testPool
		for _, r := range c.reps {
			r.Store().plant = c.storePlants
		}
	}
	faults := func(seed uint64, disks faultDisks) error {
		_, err := runFaultsWith(t, seed, 2, 24, &faultPlant{set: heldPool}, disks, true, nil, true)
		return err
	}
	peering := func(seed uint64, others uint32) error {
		_, err := runPrimaryRunIn(t, seed, &peerPlant{set: func(r *primaryRun) { heldPool(r.c) }}, false, 2, false, false, true, nil, others)
		return err
	}
	if err := faults(0, plainDisks); err != nil {
		t.Errorf("the fault run of one pool: %v", err)
	}
	if err := peering(0, 0); err != nil {
		t.Errorf("the peering run of one pool: %v", err)
	}
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 0, 9, func(seed uint64) (bool, error) { return breaks(faults(seed, sharedDisks), "") }) {
		t.Error("the fault run's pools kept every invariant")
	}
	if !seeds.Catch(t, &budget, 0, 9, func(seed uint64) (bool, error) { return breaks(peering(seed, otherPGs(seed)), "") }) {
		t.Error("the peering run's pools kept every invariant")
	}
}
