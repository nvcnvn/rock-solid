package chunkstore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// A write whose writer entry the store logged again, as it does with a write no decision settled yet, and whose first blocks
// lie in the record right after the entry's first place. That record rots, so it is not logged again, and a restart passes it as
// lost. The disk must not report the chunk whole.
func TestAWriterLoggedAgainHidesNoLostFirstBlocks(t *testing.T) {
	r := newRelogRun(t)
	n := 3 * r.s.maxWrite
	id := r.writeReq(r.hold, 0, fill(24*core.BlockSize, 7), Request{Interval: 2, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: 50, Oldest: 1})
	_ = id
	r.writeReq(r.z, 0, fill(int(n)*core.BlockSize, 1), Request{Interval: 2, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: 1, Oldest: 1})
	r.settle()
	v := r.s.Newest(testPool, r.z)
	its := r.items(v)
	for i, it := range its {
		t.Logf("item %d: kind %v lsn %d first %d count %d last %v", i, it.entry.Kind, it.lsn, it.entry.First, it.entry.Count, it.entry.Last)
	}
	if its[0].entry.Kind != disklog.EntryWriter || its[1].lsn == its[0].lsn {
		t.Skipf("the writer shares its record")
	}
	first := its[1]
	r.disk.FlipBit(first.lba, 60, 1)
	r.agePastWindow(v, 0)
	r.settle()
	for i, it := range r.items(v) {
		t.Logf("later item %d: kind %v lsn %d first %d", i, it.entry.Kind, it.lsn, it.entry.First)
	}
	r.inv.Off(invAcked)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("opens with %v, lost %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == r.z {
			t.Logf("reported %+v, lost LSN %d, first blocks' LSN %d", p, r.s.LostLSN(), first.lsn)
			if p.Whole != 0 {
				t.Errorf("the disk lost blocks %d to %d of the chunk's one write and reports it whole: %+v", first.entry.First, first.entry.First+first.entry.Count-1, p)
			}
			hold := []ChunkPeer{{Chunk: r.z, Whole: v, Logged: v}}
			replies := []peerReply{{disk: 1, decided: 2, chunks: hold}, {disk: 2, decided: 2, chunks: hold},
				{disk: 3, decided: 2, lost: r.s.LostPG(testPool, 0, 1), chunks: []ChunkPeer{p}, images: r.s.Images(testPool, 0, 1, []ChunkPeer{p}, nil)}}
			e := &PGEntry{Interval: 3, Activated: 2, Members: upMembers(1, 2, 3)}
			if listed, _ := listsOf(e, replies); !slices.Equal(listed, []uint32{3}) {
				t.Errorf("disks 1 and 2 hold the write whole, nothing was given up, and peering lists %v; want disk 3, or it serves the blocks as they were before", listed)
			}
		}
	}
}

// Disk 3 holds the chunk at the kept version with its own bytes and a later write that no decision settled. A decision after the
// give-up lists it, as another disk's copy was chosen. It restarts before its refill.
func TestADiskListedForTheChosenCopyStaysListedPastARestart(t *testing.T) {
	h := newRecoveryHarness(t)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	b := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	v, later := MakeVersion(1, 1), MakeVersion(1, 2)
	h.sync(h.persist(0, 1, 1, nil))
	h.sync(h.numbered(b, 0, 1, v, 3))
	h.sync(h.numbered(b, 1, 1, later, 4))
	restart(h)
	e := &PGEntry{Interval: 6, Activated: 5, Members: upMembers(1, 3), GiveUps: []GiveUp{{Interval: 3, Drop: true, Chunks: []core.ChunkID{b}}}}
	peer := func() (peerReply, bool) {
		got, decided := h.peerState(0, 1)
		hold := []ChunkPeer{{Chunk: b, Whole: v, Logged: v}}
		replies := []peerReply{{disk: 1, decided: e.Interval - 1, chunks: hold},
			{disk: 3, decided: decided, lost: h.s.LostPG(testPool, 0, 1), chunks: got, images: h.s.Images(testPool, 0, 1, got, nil)}}
		_, k := keep(e, replies, nil, nil, replicaPlants{})
		t.Logf("interval %d: disk 3 decided %d reports %+v, kept %+v, lists %+v", e.Interval, decided, got, k, replies[1].list)
		return replies[1], len(replies[1].list) > 0
	}
	r, listed := peer()
	if !listed {
		t.Fatal("disk 3 is not listed though another copy was chosen")
	}
	h.sync(h.persist(0, 1, 6, r.list))
	ch, _ := h.s.Index().Chunk(testPool, b)
	t.Logf("persisted: %+v", ch)
	restart(h)
	e.Interval, e.Activated = 7, 6
	if _, listed = peer(); !listed {
		t.Error("disk 3 was never refilled and is taken for one that holds the chosen copy")
	}
}

// listsOf is the disks keep lists for the one chunk, and whether it is unfound.
func listsOf(e *PGEntry, replies []peerReply) (listed []uint32, unfound bool) {
	_, k := keep(e, replies, nil, nil, replicaPlants{})
	for _, r := range replies {
		if len(r.list) > 0 {
			listed = append(listed, r.disk)
		}
	}
	return listed, slices.ContainsFunc(k, func(k keptChunk) bool { return k.unfound })
}

// The chosen copy is disk 2's, whose 14 a client read; disks 1 and 3 are listed and not refilled yet. An interval starts, disks 1
// and 3 persist its decision, and disk 2 restarts before its own is durable. No disk lost anything since the give-up, so the block
// still reads 14.
func TestTheChosenCopySurvivesADecisionOnlyOthersPersisted(t *testing.T) {
	for _, lead := range []uint32{2, 1} {
		c, x, refill := threeMute(t)
		membersInterval(c, 5, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3})
		wantBlock(t, c, x, "disk 2 leading", 14)
		healDisk(c, 1)
		c.s.Node(1).Disk(0).Hang(true)
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 6)
			_, e := t.entry(pg0)
			e.Members = upMembers(2, 1, 3)
		}), false)
		c.runFor(5 * RetryAfter)
		c.s.Crash(1, func(int, int, core.LBA) bool { return false })
		c.s.Node(1).Disk(0).Hang(false)
		c.s.Restart(1)
		t.Logf("decided: %d %d %d", c.reps[0].Store().Decided(testPool, 0, 1), c.reps[1].Store().Decided(testPool, 0, 1), c.reps[2].Store().Decided(testPool, 0, 1))
		refill()
		order := upMembers(2, 1, 3)
		if lead == 1 {
			order = upMembers(1, 2, 3)
		}
		membersInterval(c, 7, order...)
		c.runFor(20 * RetryAfter)
		st, b := readBlock(c, x)
		if st != StatusOK || b[0] != 14 {
			t.Errorf("disk %d leading: with every disk up and none lost since, the block reads as status %v, %v; it read 14 before", lead, st, b[:min(1, len(b))])
		}
		if st == StatusUnfound {
			if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err != nil {
				t.Fatal(err)
			}
			c.untilActive()
			c.runFor(20 * RetryAfter)
			st, b = readBlock(c, x)
			t.Logf("disk %d leading: after one more give-up: status %v, %v (14 was read before)", lead, st, b[:min(1, len(b))])
			if st == StatusOK && b[0] != 14 {
				t.Errorf("disk %d leading: after one more give-up the block reads %d; it read 14 before, and nobody wrote", lead, b[0])
			}
		}
	}
}

// Disk 3 went off with a write only it holds, and left the PG. Disks 1 and 2 then each lost a record of the chunk, and two
// give-ups took disk 1's copy. Disk 3 is a member again, is listed, and restarts before its refill.
func TestAReturnedDiskListedAheadServesNoOtherCopy(t *testing.T) {
	c := newRCluster(t, rtable(1, 1))
	x := chunkIn(pg0, 1, 0)
	var at [3][]core.LBA
	for _, w := range oneChunk {
		lostDroppedWrite(c, chunkIn(pg0, 1, w.chunk), w.block, w.fill)
		for d := range at {
			e, _ := c.reps[d].Store().Index().Lookup(testPool, chunkIn(pg0, 1, w.chunk), uint16(w.block))
			at[d] = append(at[d], e.Header)
		}
	}
	for _, n := range []uint32{0, 1} {
		c.s.Node(n).Disk(0).Hang(true)
	}
	was := c.listed(2, x).Whole
	c.write(pg0, x, 2*core.BlockSize, fill(core.BlockSize, 99))
	for c.listed(2, x).Whole == was {
		if !c.step() {
			t.Fatal("disk 3 never held the write")
		}
	}
	for n := range uint32(3) {
		c.s.Crash(n, func(int, int, core.LBA) bool { return false })
		c.s.Node(n).Disk(0).Hang(false)
	}
	c.off = map[int]Table{2: c.table}
	cutOff(c, 3)
	c.s.Restart(0)
	c.s.Restart(1)
	lostDroppedInterval(c, 2, upMembers(1, 2)...)
	wantBlock(t, c, x, "disks 1 and 2", 14)
	c.runFor(20 * RetryAfter)
	c.publish(c.next(func(*Table) {}), true) // the leader takes the reports that interval 2 is active and recovered
	if _, e := c.table.entry(pg0); e.Names(3) {
		t.Fatalf("the table still names disk 3: %+v", *e)
	}
	for d, k := range []int{2, 0} {
		c.s.Node(uint32(d)).Disk(0).FlipBit(at[d][k], 24, 0x10)
		c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
		c.s.Restart(uint32(d))
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
	}), false)
	c.runFor(60 * RetryAfter)
	for d := range 2 {
		got, dec, err := c.reps[d].Store().PeerState(testPool, 0, 1, nil)
		t.Logf("disk %d lost LSN %d, replays past %d, decided %d, %+v %v; active %v", d+1, c.reps[d].Store().LostLSN(), c.reps[d].Store().replayLSN, dec, got, err, c.pgActive(&c.table.Pools[0], 0))
	}
	copies := func(when string) {
		_, e := c.table.entry(pg0)
		t.Logf("%s: disk 3 up %v, interval %d, copies %d %d %d, listed %+v %+v, give-ups %+v left %v", when, c.s.Node(2).Up(), e.Interval, copyByte(c, 0, x, 0), copyByte(c, 1, x, 0), copyByte(c, 2, x, 0), c.listed(0, x), c.listed(1, x), e.GiveUps, e.Left)
	}
	copies("stopped")
	giveUpMute(c, false)
	copies("given up once")
	giveUpMute(c, true)
	copies("given up twice")
	wantBlock(t, c, x, "after the give-ups", 11)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	delete(c.off, 2)
	if !c.s.Node(2).Up() {
		c.s.Restart(2)
	}
	healDisk(c, 3)
	_, e := c.table.entry(pg0)
	k := e.Interval
	lostDroppedInterval(c, k+1, upMembers(1, 2, 3)...)
	t.Logf("disk 3 after the choice: %+v", c.listed(2, x))
	c.s.Crash(2, func(int, int, core.LBA) bool { return false })
	c.s.Restart(2)
	lostDroppedInterval(c, k+2, upMembers(1, 2, 3)...)
	t.Logf("disk 3 after its restart: %+v", c.listed(2, x))
	wantBlock(t, c, x, "disk 1 leading", 11)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
	lostDroppedInterval(c, k+3, upMembers(3, 1, 2)...)
	c.runFor(20 * RetryAfter)
	st, b := readBlock(c, x)
	if st != StatusOK || b[0] != 11 {
		t.Errorf("disk 3 leading: block 0 reads as status %v, %v; it read 11 and nobody wrote", st, b[:min(1, len(b))])
	}
	lostDroppedInterval(c, k+4, upMembers(1, 2, 3)...)
	c.runFor(20 * RetryAfter)
	st, b = readBlock(c, x)
	t.Logf("disk 1 leading again: status %v, %v; copies %d %d %d", st, b[:min(1, len(b))], copyByte(c, 0, x, 0), copyByte(c, 1, x, 0), copyByte(c, 2, x, 0))
}

// chosenRun starts where disk 2's copy, with 14, was chosen by a second give-up while disk 1, with 11, was cut off, and disk 3
// is not refilled. It then plays random intervals over the three disks: members and formers, marks, order, disks cut off, disks whose
// log hangs until they crash, refills held back or not. Nobody writes. Unless an operator gives the chunk up again, the block reads
// what it read before, or as unfound. It returns what was read when that broke, and whether the chunk was ever unfound.
func chosenRun(t *testing.T, seed uint64, plant func(*replicaPlants)) (bad string, unfound, again int) {
	r := rand.New(rand.NewPCG(seed, 405))
	c, x, _ := threeMute(t)
	if plant != nil {
		plantAll(c, plant)
	}
	cut := [3]bool{true, false, false}
	seen, log := byte(0), ""
	for range 10 {
		_, e := c.table.entry(pg0)
		k := e.Interval + 1
		var ms []Member
		for _, d := range r.Perm(3) {
			if off := r.IntN(3) == 0; off != cut[d] {
				if cut[d] = off; off {
					cutOff(c, d+1)
				} else {
					for n := range 3 {
						if n != d && !cut[n] {
							c.s.Heal(uint32(n), uint32(d))
						}
					}
					for n := 3; n < len(c.reps)+1; n++ {
						c.s.Heal(uint32(n), uint32(d))
					}
				}
			}
			switch {
			case !cut[d]:
				ms = append(ms, Member{Disk: uint32(d + 1)})
			case r.IntN(2) == 0:
				ms = append(ms, Member{Disk: uint32(d + 1), Mark: MarkDown})
			}
		}
		if !slices.ContainsFunc(ms, func(m Member) bool { return m.Mark == MarkUp }) {
			continue
		}
		hang := -1
		if r.IntN(3) == 0 {
			hang = r.IntN(3)
			c.s.Node(uint32(hang)).Disk(0).Hang(true)
		}
		held := r.IntN(2) == 0
		plantAll(c, func(p *replicaPlants) { p.noRecovery = held })
		log += fmt.Sprintf(" | %d: members %v cut %v hang %d held %v", k, ms, cut, hang+1, held)
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, k)
			_, e := t.entry(pg0)
			e.Members = ms
		}), false)
		c.runFor(core.Tick(1+r.IntN(12)) * RetryAfter)
		if hang >= 0 {
			if c.s.Node(uint32(hang)).Up() {
				c.s.Crash(uint32(hang), func(int, int, core.LBA) bool { return false })
			}
			c.s.Node(uint32(hang)).Disk(0).Hang(false)
			c.s.Restart(uint32(hang))
			c.runFor(3 * RetryAfter)
		}
		_, e = c.table.entry(pg0)
		p := c.primary(pg0)
		l, ok := c.reps[p].Lead(pg0, k)
		if !ok || !l.Active || c.reps[p].asking(pg0) {
			continue
		}
		st, b := readBlock(c, x)
		switch {
		case st == StatusUnfound:
			unfound++
			if r.IntN(2) == 0 {
				if _, err := giveUpAsLed(c, func(uint32) bool { return false }); err == nil {
					log += " give up"
					again++
					seen = 0
				}
			}
		case st == StatusOK:
			log += fmt.Sprintf(" reads %d", b[0])
			if seen != 0 && seen != b[0] {
				return fmt.Sprintf("seed %d: the block read %d, nobody wrote, and it reads %d:%s", seed, seen, b[0], log), unfound, again
			}
			seen = b[0]
		}
	}
	return "", unfound, again
}

func (r *Replica) asking(pg core.PGID) bool { i := r.lead(pg); return i >= 0 && r.leads[i].asking }

func TestReviewChosenCopyUnderRandomIntervals(t *testing.T) {
	bad, unfound, runs := 0, 0, 0
	seeds.Run(t, 0, 200, func(seed uint64) {
		b, u, _ := chosenRun(t, seed, nil)
		runs++
		if u > 0 {
			unfound++
		}
		if b != "" {
			bad++
			formers, _, _ := chosenRun(t, seed, func(p *replicaPlants) { p.formerNoSource = true })
			t.Errorf("%s (without former disks as sources: %v)", b, formers == "")
		}
	})
	t.Logf("%d runs, %d changed the block, %d left it unfound at some point", runs, bad, unfound)
}

// The case the design leaves open. Disk 1's 11 is chosen by an interval that disk 1 alone persisted and that never activated. Disk 1
// leaves the PG, the next interval chooses disk 2's 14, which is read, and disk 2 is gone before disk 3 is refilled. Recovery reads disk 1.
func TestAFormerDiskWhoseChoiceNeverActivatedServesNoOtherCopy(t *testing.T) {
	c, x, refill := threeMute(t)
	// Disk 1 is back; disks 2 and 3 hear its peering but their logs hang, so that disk 1 alone persists the choice.
	cutOff(c, 1)
	_, e := c.table.entry(pg0)
	t.Logf("interval %d, decided %d %d %d", e.Interval, c.reps[0].Store().Decided(testPool, 0, 1), c.reps[1].Store().Decided(testPool, 0, 1), c.reps[2].Store().Decided(testPool, 0, 1))
	healDisk(c, 1)
	for n := range uint32(2) {
		c.s.Node(n + 1).Disk(0).Hang(true)
	}
	step := func(k uint32, ms ...Member) {
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, k)
			_, e := t.entry(pg0)
			e.Members = ms
		}), false)
		c.runFor(5 * RetryAfter)
	}
	step(5, upMembers(1, 2, 3)...)
	for n := range uint32(2) {
		c.s.Crash(n+1, func(int, int, core.LBA) bool { return false })
		c.s.Node(n + 1).Disk(0).Hang(false)
		c.s.Restart(n + 1)
	}
	t.Logf("decided %d %d %d", c.reps[0].Store().Decided(testPool, 0, 1), c.reps[1].Store().Decided(testPool, 0, 1), c.reps[2].Store().Decided(testPool, 0, 1))
	cutOff(c, 1)
	step(6, upMembers(2, 3)...)
	_, e = c.table.entry(pg0)
	st, b := readBlock(c, x)
	t.Logf("interval 6: status %v, %v, activated %d, left %v", st, b[:min(1, len(b))], e.Activated, e.Left)
	if st != StatusOK {
		t.Skip("the state is not reached")
	}
	was := b[0]
	cutOff(c, 2)
	healDisk(c, 1)
	c.s.Partition(0, 1, false)
	refill()
	step(7, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})
	c.runFor(20 * RetryAfter)
	if st, b = readBlock(c, x); st == StatusOK && b[0] != was {
		t.Errorf("the block read %d, nobody wrote, and it reads %d with no error", was, b[0])
	}
	t.Logf("interval 7: status %v, %v", st, b[:min(1, len(b))])
}
