package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The index keeps that the disk's node stood still through a restore, for each PG until it decides after that, for both halves of one that splits meanwhile. A
// decision from before it, replayed again, ends nothing, and a second restore starts over.
func TestTheIndexKeepsThatTheDiskStoodStillUntilEachPGDecides(t *testing.T) {
	x := newIndex(t)
	apply := func(lsn uint64, e disklog.Entry) {
		t.Helper()
		if err := x.Apply(&disklog.Event{Kind: disklog.Durable, LSN: lsn, Entries: []disklog.Entry{e}}); err != nil {
			t.Fatal(err)
		}
		if err := x.Check(); err != nil {
			t.Fatal(err)
		}
	}
	says := func(when string, pgs uint32, want ...bool) {
		t.Helper()
		var got []bool
		for pg := range pgs {
			got = append(got, x.undecidedSince(StoodPool, testPool, pg, pgs))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the PGs in doubt are %v, want %v", when, got, want)
		}
		if x.LostPG(testPool, 0, pgs) {
			t.Errorf("%s: PG 0 answers lost", when)
		}
	}
	apply(4, disklog.DecisionEntry(testPool, 1, 2, 3))
	says("with no restore", 2, false, false)
	apply(5, disklog.StoodEntry())
	says("after the restore", 2, true, true)
	apply(4, disklog.DecisionEntry(testPool, 1, 2, 3))
	says("a decision of before replayed", 2, true, true)
	apply(6, disklog.DecisionEntry(testPool, 0, 2, 4))
	says("PG 0 decided", 2, false, true)
	says("split", 4, false, false, true, true)
	apply(7, disklog.DecisionEntry(testPool, 2, 4, 5))
	says("a half of PG 1 decided", 4, false, false, false, true)
	apply(8, disklog.StoodEntry())
	says("after another restore", 4, true, true, true, true)
	if !Reserved(StoodPool) {
		t.Error("a chunk may use the pool ID the index keeps this under")
	}
	if x.keep(StoodPool, testPool, core.ChunkID{Volume: 1}, 9); x.Check() == nil {
		t.Error("the index check takes a chunk kept under it")
	}
	if new(Store).Stood(testPool, 0, 1) {
		t.Error("a store that serves nothing yet says its node stood still")
	}
}

// A disk in doubt whose log refused the record at first, or that took a checkpoint and restarted, or whose pool splits, still says so, and its PG
// waits for the disk that lacks the punch. Planted, the refused record counts as logged and the chunk is freed.
func TestADiskKeepsItsDoubtAfterARestore(t *testing.T) {
	for _, o := range []struct {
		name                      string
		refused                   int
		restarts, splits, planted bool
	}{
		{name: "the log refuses the record", refused: 9},
		{name: "the log refuses the record, taken for logged", refused: 9, planted: true},
		{name: "a checkpoint and a restart", restarts: true},
		{name: "the pool splits", splits: true},
	} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			c, ch, _ := orderedBefore(t, 3, 1, PurgerSession(3), SessionTable{}, false, nil)
			c.reps[1].Store().plant.standsRefused = o.refused
			c.reps[1].plant.standForgotten = o.planted
			c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 1)
			c.runFor(1000)
			if left := c.reps[1].Store().plant.standsRefused; left != max(o.refused-1, 0) {
				t.Errorf("the log refused the record %d times within %d us", o.refused-left, 1000)
			}
			if o.restarts {
				c.call(1, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) { r.st.beginCheckpoint(ctx, true, &r.sout) })
				c.runFor(5_000_000)
				if c.s.CrashRandom(1); !c.s.Node(1).Up() {
					c.s.Restart(1)
				}
				c.runFor(1_000_000)
			}
			c.s.CrashFor(0, awayFor)
			pg := pg0
			if o.splits {
				next := cloneTable(split(cloneTable(c.table)))
				pg.Index = core.PGIndexOf(ch.Hash(), uint32(len(next.Pools[0].PGs)))
				for _, d := range []uint32{1, 3} {
					mark(&next, pg, d, MarkDown)
				}
				c.noteTable(&next)
				c.hand(next, 1)
				c.runFor(5_000_000)
			} else {
				c.handOver(func(t *Table) {
					_, e := t.entry(pg0)
					setInterval(t, pg0, e.Interval+1)
					mark(t, pg0, 1, MarkDown)
					mark(t, pg0, 3, MarkDown)
				})
			}
			c.runFor(core.Tick(o.refused) * RetryAfter)
			_, e := c.table.entry(pg)
			if got := c.reps[1].PeeringHeld(pg, e.Interval); slices.Contains(got, 3) == o.planted {
				t.Errorf("the peering waits for %v", got)
			}
			if o.splits {
				return
			}
			c.back(0)
			c.back(2)
			c.handUp(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, 1, MarkUp)
				mark(t, pg0, 3, MarkUp)
			})
			for d := range 3 {
				if got := c.diskBlock(d, ch, 0); (got[0] == 0x11) == o.planted {
					t.Errorf("disk %d holds %#x", d+1, got[0])
				}
			}
		})
	}
}

// Only the disk that led the interval it last decided, in the run that heard of the restore, vouches for its punches: not after its store's index was
// rebuilt, nor for the PG that has the number after a split.
func TestOnlyTheRunThatLedAnIntervalVouchesForItsPunches(t *testing.T) {
	t.Parallel()
	c := clusterOf(t, 3, 2)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1)
	c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0, 1)
	c.runFor(1_000_000)
	lead, other := c.reps[0], c.reps[1]
	for _, x := range []struct {
		name         string
		r            *Replica
		pgs, decided uint32
		want         stood
	}{{"the primary", lead, 1, 2, stoodLed}, {"a member", other, 1, 2, stoodDoubt}, {"the primary of another interval", lead, 1, 1, stoodDoubt}, {"after a split", lead, 2, 2, stoodDoubt}} {
		if got := x.r.stood(pg0, x.pgs, x.decided); got != x.want {
			t.Errorf("%s says %d, want %d", x.name, got, x.want)
		}
	}
	made := lead.peerID
	c.setSessions(SessionTable{Version: 4, Next: 2, Live: []uint64{1}, Purgers: 9}, 0)
	if lead.peerID != made {
		t.Error("an older session table, which the store does not take, has the disk log a restore")
	}
	c.sessions = SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
	lead.run++
	if got := lead.stood(pg0, 1, 2); got != stoodDoubt {
		t.Errorf("a later run says %d, want %d", got, stoodDoubt)
	}
	lead.standing = standing{id: persistBit | 1<<40, run: lead.run - 1}
	c.runFor(1_000_000)
	if lead.standing.id != 0 {
		t.Error("the record that a run of the store took with it is not logged again")
	}
	// As a rebuild of the index leaves a lead of the interval, whose punches of before this run knows nothing of.
	lead.leads[lead.lead(pg0)].active = false
	c.setSessions(SessionTable{Version: 7, Next: 2, Live: []uint64{1}, Purgers: 5}, 0)
	if got := lead.stood(pg0, 1, 2); got != stoodDoubt {
		t.Errorf("the lead a rebuild left says %d of another restore, want %d", got, stoodDoubt)
	}
}
