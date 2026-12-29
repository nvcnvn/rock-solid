package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A primary that learns an interval with a member to copy to copies no chunk that no client write
// waits on until a leader's answer hands it grants as of the table it learned the interval from: a
// grant raised just before that table counts in no total from an older one.
func TestACopyWaitsForGrantsAsOfItsInterval(t *testing.T) {
	c := admitCluster(t, 90)
	ch := chunkIn(pg0, 4, 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.writeWhole(pg0, ch, 0, 2, 3)
	c.reps[0].plant.noRecovery = true
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.grantsAsOf = 0 })
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.settle()
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		learned := r.leads[r.lead(pg0)].learned
		r.SetDisk(3, 1000*core.BlocksPerChunk, 0)
		r.plant.noRecovery = false
		if !r.GrantsAsOf(learned - 1) {
			t.Fatal("grants as of an older table refused")
		}
		r.recoverWork(ctx, out)
		if l := &r.leads[r.lead(pg0)]; !l.roomless || len(r.recs) != 0 {
			t.Fatalf("copying with grants as of epoch %d, the interval learned at %d: roomless %v, %d copies", learned-1, learned, l.roomless, len(r.recs))
		}
		if !r.GrantsAsOf(learned) {
			t.Fatal("grants as of the interval's table refused")
		}
		r.recoverWork(ctx, out)
		if len(r.recs) != 1 {
			t.Fatalf("%d copies with grants as of the interval's table", len(r.recs))
		}
		if r.GrantsAsOf(learned - 1) {
			t.Fatal("grants as of an older table taken after newer ones")
		}
	})
}

// raiseBeforeRefill is P20 at a grant of 12 chunks, a quarter of it held: a disk is lost, and once
// it is down and the leader raises grants again, the daemon takes its whole grant and an operator
// declares the disk lost at the same instant, so the refill's table follows the raise before any
// primary's node hears of it; or, if during, the disk is declared lost first and the daemon asks
// for its whole grant each second of the refill. Once the refill is Stuck or done, it flushes
// (1 + k) × the grant it holds, one after another, and returns how many landed, each within 2 s and its disk's room,
// before the first that did not, and how many the grant covers.
func raiseBeforeRefill(t *testing.T, seed uint64, during bool, plant func(*authority, *rcluster)) (uint64, uint64) {
	x := newGrantRoom(t, seed, 286, 34, plant)
	full := x.g
	small := x.renew(full/4) / grantSpan * grantSpan
	x.g = small
	lost := 1 + uint32(seed%4)
	x.r.lose(lost)
	down := func() bool {
		_, ds := x.a.cp.Table()
		return slices.ContainsFunc(ds, func(d RecordedDisk) bool { return d.ID == lost && !d.Up })
	}
	for i := 0; !down(); i++ {
		if i == 30 {
			t.Fatalf("seed %d: disk %d never marked down", seed, lost)
		}
		x.r.tick(1_000_000)
		x.renew(small)
	}
	raise := func(fatal bool) {
		for i := 0; x.g == small; i++ {
			if i == 30 {
				if fatal {
					t.Fatalf("seed %d: no grant raised with disk %d down", seed, lost)
				}
				return
			}
			x.r.tick(1_000_000)
			x.g = x.renew(full) / grantSpan * grantSpan
		}
	}
	if !during {
		raise(true)
	}
	if err := x.r.lost(lost); err != nil {
		t.Fatalf("seed %d: disk %d not declared lost: %v", seed, lost, err)
	}
	// The leader sends each table as it commits: the one that records the refill's interval may reach a primary before its next grants, a report interval away.
	for range 100 {
		x.c.runFor(10_000)
		x.r.publish()
	}
	if during {
		raise(false)
	}
	recovered := func() bool {
		tbl, _ := x.a.cp.Table()
		return !slices.ContainsFunc(tbl.Pools[0].PGs, func(e PGEntry) bool { return !e.Recovered })
	}
	for at := x.c.s.Time(); !x.stuck && !recovered() && x.c.s.Time()-at < StuckAfter+30_000_000; {
		x.r.tick(1_000_000)
		x.renew(x.g)
	}
	flushes := (1 + ReuseBudget) * x.g / grantSpan
	for i := range flushes {
		if !x.lands(i) {
			return i, flushes
		}
	}
	return flushes, flushes
}

// A grant raised while a disk is down, and the table that replaces the disk committed at once
// after it, within the report interval: the primaries copy nothing until they hold grants as of
// that table, so every flush the raised grant covers lands; copying under the totals from before
// the raise takes their room.
func TestARaiseJustBeforeARefillWaitsForThePrimaries(t *testing.T) {
	if landed, flushes := raiseBeforeRefill(t, 1, false, nil); landed != flushes {
		t.Fatalf("%d of %d granted flushes landed", landed, flushes)
	}
	before := func(a *authority, c *rcluster) { plantAll(c, func(p *replicaPlants) { p.copyBeforeGrants = true }) }
	if !seeds.Catch(t, nil, 1, seeds.For(29, 30), func(seed uint64) (bool, error) {
		landed, flushes := raiseBeforeRefill(t, seed, false, before)
		return landed != flushes, nil
	}) {
		t.Error("copying before the grants, every granted flush landed")
	}
}

// The daemon asks for its whole grant each second while a lost disk's PGs refill: the leader
// raises nothing while they copy, so every flush the grant it holds covers lands.
func TestNoGrantIsRaisedWhileARefillCopies(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		if landed, flushes := raiseBeforeRefill(t, seed, true, nil); landed != flushes {
			t.Fatalf("seed %d: %d of %d granted flushes landed", seed, landed, flushes)
		}
	})
}
