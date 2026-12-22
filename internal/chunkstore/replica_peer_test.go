package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// moveOff is interval 2 of PG 0 moving its primary from disk 1, marked down, to disk 2.
func moveOff(t *Table) {
	setInterval(t, pg0, 2)
	_, e := t.entry(pg0)
	e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}
}

// Interval 2 moves PG 0's primary off disk 1, which disks 2 and 3 grant a lease. If disk 1 adopts
// the table too, its next lease request reports it and peering waits at most a heartbeat; if it
// does not, the grantors join peering only once their grants to it end, 3 to 4 s later.
func TestAGrantorJoinsNoPeeringMovingThePrimaryOffAHolder(t *testing.T) {
	t.Parallel()
	for _, adopted := range []bool{true, false} {
		c := newRCluster(t, rtable(4, 2))
		next := c.next(moveOff)
		start := c.s.Time()
		if adopted {
			c.publish(next, true)
		} else {
			c.table = next
			for d := 1; d <= 2; d++ {
				c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, next, out) })
			}
			c.untilActive()
		}
		took := c.s.Time() - start
		if adopted && took > lease.DefaultConfig.Heartbeat+200_000 || !adopted && (took < 2_900_000 || took > lease.DefaultConfig.Lease+200_000) {
			t.Fatalf("adopted %v: peering took %d µs", adopted, took)
		}
	}
}

// A member that restarted joins no peering until both its clocks show one lease: interval 2 of PG
// 0, published half a second after disk 3 restarted, activates only once disk 3's wait is over.
func TestARestartedMemberJoinsNoPeeringDuringItsWait(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.s.CrashRandom(2)
	c.s.Restart(2)
	for !c.s.Node(2).Up() && c.step() {
	}
	start := c.s.Time()
	c.runFor(500_000)
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), true)
	if took := c.s.Time() - start; took < 3_800_000 {
		t.Fatalf("peering ended %d µs after disk 3 restarted", took)
	}
}

// A primary reports each activation on every heartbeat until a table records it, then stops.
func TestAnActivationIsReportedUntilATableRecordsIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	want := PGReport{PGFields: PGFields{Epoch: 1, PG: pg0, Interval: 1}, PGCount: 4}
	count := func() int {
		return len(slices.DeleteFunc(slices.Clone(c.activations), func(a PGReport) bool { return a != want }))
	}
	before := count()
	c.runFor(2*RetryAfter + 100_000)
	if before == 0 || count() < before+2 {
		t.Fatalf("reported %d times at boot and %d since", before, count()-before)
	}
	c.publish(c.next(func(*Table) {}), false)
	c.runFor(RetryAfter)
	before = count()
	c.runFor(2 * RetryAfter)
	if count() != before {
		t.Fatalf("reported %d times after a table recorded it", count()-before)
	}
}

// Under min_live 1, disk 3, down in interval 1, becomes PG 0's primary in interval 2 and lacks 1.1, which peering
// keeps from disk 2: disk 3 lists it, and while recovery has not brought it 1.1 a partial-block
// write to the chunk waits, as does a whole-block write to it, since the primary lists the chunk,
// while a partial write to another chunk goes ahead. Recovery then lets the held writes go, the
// partial one merged on 1.1's byte.
func TestAPartialWriteWaitsForTheKeptVersion(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members[2].Mark = MarkDown
	c := newRCluster(t, tbl)
	ch, other := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.reps[2].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1, Mark: MarkDown}, {Disk: 2}}
	}), true)
	if x, _ := c.reps[2].Store().Index().Chunk(testPool, ch); x.ListedIn != 2 || x.Listed != MakeVersion(1, 1) {
		t.Fatalf("disk 3 lists %+v", x)
	}
	wait := c.write(pg0, ch, 10, []byte{2})
	whole := c.write(pg0, ch, core.BlockSize, make([]byte, core.BlockSize))
	elsewhere := c.write(pg0, other, 10, []byte{3})
	c.settle()
	for _, w := range []core.RequestID{wait, whole} {
		if _, ok := c.cl.replies[w]; ok {
			t.Fatalf("request %d went ahead", w)
		}
	}
	if rp := c.reply(elsewhere); rp.Status != StatusOK {
		t.Fatalf("answered %+v", rp)
	}
	c.reps[2].plant.noRecovery = false
	for _, w := range []core.RequestID{wait, whole} {
		c.until(w)
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("held request %d answered %+v", w, rp)
		}
	}
	if got := c.readNow(pg0, ch, 0, 11); got[0] != 1 || got[10] != 2 {
		t.Fatalf("block 0 reads %v", got)
	}
}

// Interval 2 of PG 0, the last activated, runs under min_live 1 with only disk 1 live and takes
// 2.1. Interval 3 moves the primary to disk 2, which crashed, so it never activates; interval 4 moves
// it to disk 3. Peering in 4 must stop interval 2 as well as 3, so it waits for disk 1, crashed too
// and then in its restart wait, and keeps 2.1 once disk 1 answers.
func TestPeeringStopsEveryIntervalSinceTheLastActivated(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 1))
	ch := chunkIn(pg0, 4, 0)
	c.publish(c.next(func(t *Table) {
		mark(t, pg0, 2, MarkDown)
		_, e := t.entry(pg0)
		e.Members[2].Mark = MarkDown
	}), true)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.s.CrashRandom(0)
	c.s.CrashRandom(1)
	for _, ms := range [][]Member{{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}, {{Disk: 3}, {Disk: 2, Mark: MarkDown}, {Disk: 1, Mark: MarkDown}}} {
		c.table = c.next(func(t *Table) {
			_, e := t.entry(pg0)
			setInterval(t, pg0, e.Interval+1)
			e.Members = ms
		})
		c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, c.table, out) })
	}
	c.runFor(2 * RetryAfter)
	if l := c.reps[2].leads[c.reps[2].lead(pg0)]; l.active {
		t.Fatalf("interval 4 activated without disk 1, the only live member of interval 2, keeping %+v", l.kept)
	}
	if !c.s.Node(0).Up() {
		c.s.Restart(0)
	}
	c.untilActive()
	if x, _ := c.reps[2].Store().Index().Chunk(testPool, ch); x.ListedIn != 4 || x.Listed != MakeVersion(2, 1) {
		t.Fatalf("disk 3 lists %+v", x)
	}
}

// Disk 3, down in interval 2, misses 2.1 of block 0 and lists it in interval 3, where, with
// recovery held off, a whole-block write to block 1 brings its copy of the chunk to 3.1 while its
// block 0 stays at 1.1; writeOnLister lets that write land, as the hold on its list stops it. Leading
// interval 4, which keeps 3.1, it still lists the chunk: a partial write to block 0 waits rather than
// merging on 1.1 and losing 2.1's byte, until recovery brings it 2.1.
func TestAPartialWriteWaitsWhileThePrimaryListsTheChunk(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.until(c.write(pg0, ch, 0, []byte{2}))
	c.reps[0].plant.noRecovery = true
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.until(c.write(pg0, ch, core.BlockSize, make([]byte, core.BlockSize)))
	c.reps[2].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 4)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 1}, {Disk: 2}}
	}), true)
	if x, _ := c.reps[2].Store().Index().Chunk(testPool, ch); x.Version != MakeVersion(3, 1) || x.ListedIn != 4 {
		t.Fatalf("disk 3 holds %+v", x)
	}
	w := c.write(pg0, ch, 1, []byte{3})
	c.settle()
	if rp, ok := c.cl.replies[w]; ok {
		t.Fatalf("the partial write was answered %+v; disk 3's block 0 reads %v", rp, c.diskBlock(2, ch, 0)[:2])
	}
	c.reps[2].plant.noRecovery = false
	c.until(w)
	if got := c.readNow(pg0, ch, 0, 2); c.reply(w).Status != StatusOK || got[0] != 2 || got[1] != 3 {
		t.Fatalf("the held write answered %+v and block 0 reads %v", c.reply(w), got)
	}
}

// Node 3's disk 3, which took 1.1, is formatted again and comes back as disk 4 while the table
// still lists disk 3 up at node 3. Interval 2 moves PG 0's primary to disk 2; disk 4 does not
// answer peering for disk 3, so peering waits for disk 3 rather than dropping 1.1.
func TestADiskFormattedAgainAnswersNoPeeringForItsOldID(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.logs[2], c.reformat[2] = 0xf0f0, true
	c.onFormat = func(int) uint32 { return 4 }
	c.s.CrashRandom(2)
	c.s.Restart(2)
	for !c.s.Node(2).Up() && c.step() {
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}
	}), false)
	c.runFor(3 * lease.DefaultConfig.Lease)
	if l := c.reps[1].leads[c.reps[1].lead(pg0)]; l.active {
		t.Fatalf("interval 2 activated without disk 3, keeping %+v", l.kept)
	}
}

// Regression (seed 47 of TestPeeringKeepsAcknowledgedWritesAcrossPrimaries): node 3's disk 3,
// formatted again as disk 4, crashes while format trims its segments. It opens with no superblock,
// not as its old log over zeroed segment headers, so the node formats it again under a new log ID
// and it comes back as disk 5.
func TestADiskCrashedMidFormatComesBackUnformatted(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.until(c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1}))
	c.logs[2], c.reformat[2] = 0xf0f0, true
	next := uint32(4)
	c.onFormat = func(int) uint32 { next++; return next - 1 }
	done := 0
	c.onEvent = func(d int, ev *core.Event, after bool) {
		if d == 2 && after && ev.Kind == core.EvDiskDone {
			done++
		}
	}
	c.s.CrashRandom(2)
	c.s.Restart(2)
	for done < 10 && c.step() {
	}
	c.onEvent = nil
	c.s.CrashRandom(2)
	c.settle()
	st := c.reps[2].Store()
	if st.Err() != nil || c.ids[2] != 5 || c.logs[2] == 0xf0f0 || st.Log().Superblock().LogID != c.logs[2] {
		t.Fatalf("node 3's disk: %v, disk ID %d, log ID %#x, formatted as %#x", st.Err(), c.ids[2], st.Log().Superblock().LogID, c.logs[2])
	}
}

// Interval 2 of PG 0 runs under min_live 1 with only disk 1 live and takes a write; interval 3
// raises min_live to 2 and moves the primary to disk 2. Peering judges interval 2 by the min_live it
// ran under, so it waits for disk 1, crashed and then in its restart wait, and keeps 2.1 once disk 1
// answers.
func TestPeeringJudgesAPastIntervalByItsOwnMinLive(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 1))
	ch := chunkIn(pg0, 4, 0)
	c.publish(c.next(func(t *Table) {
		mark(t, pg0, 2, MarkDown)
		_, e := t.entry(pg0)
		e.Members[2].Mark = MarkDown
	}), true)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.s.CrashRandom(0)
	c.table = c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		t.Pools[0].MinLive = 2
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}
	})
	for d := 1; d <= 2; d++ {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, c.table, out) })
	}
	c.runFor(2 * RetryAfter)
	if l := c.reps[1].leads[c.reps[1].lead(pg0)]; l.active {
		t.Fatal("interval 3 activated without disk 1, the only live member of interval 2")
	}
	if !c.s.Node(0).Up() {
		c.s.Restart(0)
	}
	c.untilActive()
	if x, _ := c.reps[1].Store().Index().Chunk(testPool, ch); x.ListedIn != 3 || x.Listed != MakeVersion(2, 1) {
		t.Fatalf("disk 2 lists %+v", x)
	}
}

// Interval 2 moves PG 0's primary off disk 1 to disk 2, and disk 3's acknowledgments of its missing
// list are lost: disk 2 reports no activation and answers no held write until disk 3's
// acknowledgment arrives, so no decision is acted on before every member persisted its list.
func TestNoActivationBeforeEveryMemberPersistedItsList(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.drop = func(d int, a *core.Action) bool {
		return d == 2 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPersistAck
	}
	c.publish(c.next(moveOff), false)
	w := c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	acts := len(c.activations)
	c.runFor(3 * RetryAfter)
	if x := c.reps[2].Store().Index().Decided(testPool, 0, 4); x != 2 {
		t.Fatalf("disk 3 persisted the decision of interval %d", x)
	}
	if l := c.reps[1].leads[c.reps[1].lead(pg0)]; l.active || len(c.activations) > acts && slices.ContainsFunc(c.activations[acts:], func(a PGReport) bool { return a.PG == pg0 }) {
		t.Fatal("disk 2 activated before disk 3 acknowledged its list")
	}
	if rp, ok := c.cl.replies[w]; ok {
		t.Fatalf("the held write was answered %+v", rp)
	}
	c.drop = nil
	c.until(w)
}

// Peering of a PG given up reaches only the past intervals after the give-up; with skipPastGiveUp, none.
func TestPeeringSkipsGivenUpIntervals(t *testing.T) {
	e := &PGEntry{Interval: 5, Activated: 1, GiveUps: []GiveUp{{Interval: 3, All: true}}}
	var r Replica
	if r.peers(e, 3) || !r.peers(e, 4) {
		t.Fatalf("interval 3 reached %v, 4 %v", r.peers(e, 3), r.peers(e, 4))
	}
	r.plant.skipPastGiveUp = true
	if r.peers(e, 4) {
		t.Fatal("skipPastGiveUp reaches interval 4")
	}
	// Interval 3 activated, and some chunks it left unfound were given up: only it can say what the others hold.
	found := &PGEntry{Interval: 4, Activated: 1, GiveUps: []GiveUp{{Interval: 3, Drop: true}}}
	r = Replica{}
	if r.peers(found, 2) || !r.peers(found, 3) {
		t.Fatalf("interval 2 reached %v, 3 %v", r.peers(found, 2), r.peers(found, 3))
	}
	if r.plant.skipPastFound = true; r.peers(found, 3) {
		t.Fatal("skipPastFound reaches interval 3")
	}
}

// A peering primary names the members it has not heard from and how often it asked them, as its
// node's facts report: disk 3, crashed, never answers interval 2's request, which disk 1 sends
// again every RetryAfter, until it restarts and peering ends.
func TestPeeringWaitsNameTheMembersNotHeardFrom(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.s.CrashRandom(2)
	next := c.next(func(t *Table) { setInterval(t, pg0, 2) })
	c.noteTable(&next)
	c.table = next
	for d := range 2 {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, next, out) })
	}
	c.runFor(3*RetryAfter + 100_000)
	if waits, asked, persist := c.reps[0].PeeringWaits(pg0, 2, nil); !slices.Equal(waits, []uint32{3}) || asked < 3 || persist {
		t.Fatalf("peering waits on %v, asked %d times, persisting %v", waits, asked, persist)
	}
	if !c.s.Node(2).Up() {
		c.s.Restart(2)
	}
	c.untilActive()
	if waits, asked, _ := c.reps[0].PeeringWaits(pg0, 2, nil); len(waits) != 0 || asked != 0 {
		t.Fatalf("active, peering waits on %v, asked %d times", waits, asked)
	}
}
