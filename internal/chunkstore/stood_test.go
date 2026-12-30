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
// waits for the disk that lacks the punch. Planted, the refused record counts as logged,
// or the punch takes the place of the write that only the down disk holds whole, and the chunk is freed.
func TestADiskKeepsItsDoubtAfterARestore(t *testing.T) {
	for _, o := range []struct {
		name                      string
		refused                   int
		restarts, splits, planted bool
		above, sweeper            bool
	}{
		{name: "the log refuses the record", refused: 9},
		{name: "the log refuses the record, taken for logged", refused: 9, planted: true},
		{name: "the punch taken for the version it lies over", refused: 9, above: true},
		{name: "a sweeper's punch", refused: 9, sweeper: true},
		{name: "a sweeper's punch, taken for the version it lies over", refused: 9, sweeper: true, above: true},
		{name: "a checkpoint and a restart", restarts: true},
		{name: "the pool splits", splits: true},
	} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			session := PurgerSession(3)
			if o.sweeper {
				session = SweeperSession(1)
			}
			c, ch, _ := orderedBefore(t, 3, 1, session, SessionTable{}, false, nil)
			c.reps[1].Store().plant.standsRefused = o.refused
			c.reps[1].plant.standForgotten = o.planted
			c.reps[1].plant.heldAboveDoubted = o.above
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
				if got := c.diskBlock(d, ch, 0); (got[0] == 0x11) == (o.planted || o.above) {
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
	c, ch, _ := orderedBefore(t, 3, 2, PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false, nil)
	c.runFor(1_000_000)
	lead, other := c.reps[0], c.reps[1]
	half := core.PGID{Pool: pg0.Pool, Index: core.PGIndexOf(ch.Hash(), 2)}
	for _, x := range []struct {
		name         string
		r            *Replica
		pg           core.PGID
		pgs, decided uint32
		want         stood
	}{
		{"the primary", lead, pg0, 1, 2, stoodLed},
		{"a member", other, pg0, 1, 2, stoodDoubt},
		{"the primary, of another interval", lead, pg0, 1, 1, 0},
		{"the primary, of the half with the punch", lead, half, 2, 2, stoodDoubt},
		{"a member, of the half with the punch", other, half, 2, 2, stoodDoubt},
		{"a member, of the other half", other, core.PGID{Pool: pg0.Pool, Index: 1 - half.Index}, 2, 2, 0},
	} {
		if got := x.r.stood(x.pg, x.pgs, x.decided); got != x.want {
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
	if lead.st.holdsEnded(testPool+1, 0, 1, 2) {
		t.Error("the disk tells another pool's group of the punch")
	}
	// A recovery write names the punches its source knew, of earlier intervals, among its own entries.
	ops := lead.st.chunks[lead.st.chunkOf[PoolChunk{testPool, ch}]].pending
	named := func(from, to disklog.EntryKind) {
		for _, oi := range ops {
			for i := range lead.st.ops[oi].items {
				if e := &lead.st.ops[oi].items[i].entry; e.Kind == from {
					e.Kind = to
				}
			}
		}
	}
	if named(disklog.EntryWriter, disklog.EntryResend); lead.stood(pg0, 1, 2) != 0 {
		t.Error("a punch a recovery write names counts as one of the write's interval")
	}
	named(disklog.EntryResend, disklog.EntryWriter)
	// A dropped punch stays in line behind an undecided write before it.
	for _, oi := range ops {
		lead.st.ops[oi].dropped = true
	}
	if got := lead.stood(pg0, 1, 2); got != 0 {
		t.Errorf("a disk that dropped the punch says %d", got)
	}
}

// A disk says it holds a punch in doubt for each ended purger's or sweeper's punch of the interval asked of, in the PG asked of, also once a split renumbered the PG, until
// its sender said it heard the answer. A newer term of the purger forgets an older one's punch only where the punch's own PG went on to a later interval:
// not in the same interval, nor in the PG's other half. Planted, it forgets there too.
func TestAPunchInDoubtIsToldUntilItsAnswerIsHeard(t *testing.T) {
	t.Parallel()
	half := func(n, i uint32) core.ChunkID { return chunkIn(core.PGID{Pool: testPool, Index: n}, 2, i) }
	purger, now := PurgerSession(3), PurgerSession(4)
	type punch struct {
		c                         core.ChunkID
		interval, pgs             uint32
		session, term, id, oldest uint64
	}
	old := punch{c: half(1, 0), interval: 2, pgs: 1, session: purger, term: 5, id: 7, oldest: 7}
	then := func(c core.ChunkID, interval, pgs uint32, term, id, oldest uint64) punch {
		return punch{c: c, interval: interval, pgs: pgs, session: purger, term: term, id: id, oldest: oldest}
	}
	for _, o := range []struct {
		name        string
		first       punch
		more        []punch
		pg, pgs, k  uint32
		want, plant bool
	}{
		{name: "alone", first: old, pgs: 1, k: 2, want: true, plant: true},
		{name: "of another interval", first: old, pgs: 1, k: 3},
		{name: "in the half that has it", first: old, pg: 1, pgs: 2, k: 2, want: true, plant: true},
		{name: "in the other half", first: old, pg: 0, pgs: 2, k: 2},
		{name: "of a purger of now", first: punch{c: half(1, 0), interval: 2, pgs: 1, session: now, term: 5, id: 7, oldest: 7}, pgs: 1, k: 2},
		{name: "of a client", first: punch{c: half(1, 0), interval: 2, pgs: 1, session: 1, term: 5, id: 7, oldest: 7}, pgs: 1, k: 2},
		{name: "of a sweeper", first: punch{c: half(1, 0), interval: 2, pgs: 1, session: SweeperSession(1), term: 5, id: 7, oldest: 7}, pgs: 1, k: 2, want: true, plant: true},
		{name: "heard, before one of a later interval", first: old, more: []punch{then(half(1, 1), 3, 1, 5, 8, 8)}, pgs: 1, k: 2},
		{name: "unheard, before one of a later interval", first: old, more: []punch{then(half(1, 1), 3, 1, 5, 8, 7)}, pgs: 1, k: 2, want: true, plant: true},
		{name: "a newer term, in a later interval", first: old, more: []punch{then(half(1, 1), 3, 1, 6, 1, 1)}, pgs: 1, k: 2},
		{name: "a newer term, in the other half", first: old, more: []punch{then(half(0, 0), 3, 2, 6, 1, 1)}, pg: 1, pgs: 2, k: 2, want: true},
		{name: "two newer terms, in the same interval", first: old, more: []punch{then(half(1, 1), 2, 1, 6, 1, 1), then(half(1, 2), 3, 2, 7, 1, 1)}, pg: 1, pgs: 2, k: 2},
	} {
		for _, planted := range []bool{false, true} {
			x := newIndex(t)
			x.plant = &plants{stoodPlants: stoodPlants{termForgetsDoubt: planted}}
			for i, p := range append([]punch{o.first}, o.more...) {
				v := MakeVersion(p.interval, uint32(i+1))
				if err := x.Apply(&disklog.Event{Kind: disklog.Durable, LSN: uint64(i + 1), Entries: []disklog.Entry{
					disklog.WriterEntry(testPool, p.c, v, p.pgs, p.session, p.term, p.id, p.oldest),
					last(disklog.PunchEntry(testPool, p.c, v, 0, core.BlocksPerChunk))}}); err != nil {
					t.Fatal(err)
				}
			}
			s := &Store{ix: x, fence: SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}}
			if want := map[bool]bool{false: o.want, true: o.plant}[planted]; s.holdsEnded(testPool, o.pg, o.pgs, o.k) != want {
				t.Errorf("%s, planted %v: want %v", o.name, planted, want)
			}
		}
	}
	x, c := newIndex(t), half(0, 0)
	s := &Store{ix: x, fence: SessionTable{Next: 2, Purgers: 4}}
	for i, term := range []uint64{5, 6} {
		v := MakeVersion(2, uint32(i+1))
		if err := x.Apply(&disklog.Event{Kind: disklog.Durable, LSN: uint64(i + 1), Entries: []disklog.Entry{
			disklog.WriterEntry(testPool, c, v, 1, purger, term, 7, 7), last(disklog.PunchEntry(testPool, c, v, 0, core.BlocksPerChunk))}}); err != nil {
			t.Fatal(err)
		}
		c = half(1, 0)
	}
	if !s.holdsEnded(testPool, 0, 2, 2) || !s.holdsEnded(testPool, 1, 2, 2) {
		t.Error("a newer term's punch in the same interval has an older one's forgotten")
	}
}

func last(e disklog.Entry) disklog.Entry {
	e.Last = true
	return e
}
