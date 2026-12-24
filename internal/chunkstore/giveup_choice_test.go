package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// threeMute is PG 0 on disks 1, 2 and 3 with oneChunk's writes acknowledged on each; disk 1 lost the record of 14, disks 2
// and 3 that of 11. A first give-up left the chunk unfound, and a second one takes one copy, while disk 1 is cut off. Until
// refill is called no refill has reached the chunk.
func threeMute(t *testing.T) (c *rcluster, x core.ChunkID, refill func()) {
	t.Helper()
	tbl := rtable(1, 1)
	c = newRCluster(t, tbl)
	x = chunkIn(pg0, 1, 0)
	var at [3][]core.LBA
	for _, w := range oneChunk {
		lostDroppedWrite(c, chunkIn(pg0, 1, w.chunk), w.block, w.fill)
		for d := range at {
			e, ok := c.reps[d].Store().Index().Lookup(testPool, chunkIn(pg0, 1, w.chunk), uint16(w.block))
			if !ok || e.Header == 0 {
				t.Fatalf("disk %d logged no record of %+v", d+1, w)
			}
			at[d] = append(at[d], e.Header)
		}
	}
	for d, k := range []int{2, 0, 0} {
		disklogtest.RotHeader(c.s.Node(uint32(d)).Disk(0), at[d][k], 24, 0x10)
		c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
		c.s.Restart(uint32(d))
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Activated = 1
	}), false)
	c.runFor(60 * RetryAfter)
	nobodyGone := func(uint32) bool { return false }
	if _, err := giveUpAsLed(c, nobodyGone); err != nil {
		t.Fatal(err)
	}
	c.untilActive()
	c.runFor(20 * RetryAfter)
	if st, _ := readBlock(c, x); st != StatusUnfound {
		t.Fatalf("after the first give-up the chunk reads as status %v", st)
	}
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	cutOff(c, 1)
	if _, err := giveUpAsLed(c, nobodyGone); err != nil {
		t.Fatal(err)
	}
	c.runFor(3 * RetryAfter)
	return c, x, func() { plantAll(c, func(p *replicaPlants) { p.noRecovery = false }) }
}

func healDisk(c *rcluster, disk uint32) {
	for n := range uint32(len(c.reps)) {
		if n != disk-1 {
			c.s.Heal(n, disk-1)
		}
	}
}

func membersInterval(c *rcluster, k uint32, ms ...Member) {
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		was := *e
		left := leftBehind(e.Left, &was, ms, placementPlants{})
		setInterval(t, pg0, k)
		e.Members, e.Left = ms, left
	}), true)
	c.runFor(3 * RetryAfter)
}

func wantBlock(t *testing.T, c *rcluster, x core.ChunkID, when string, want byte) {
	t.Helper()
	if st, b := readBlock(c, x); st != StatusOK || b[0] != want {
		t.Fatalf("%s: block 0 reads as status %v, byte %v; want %d", when, st, b[:min(1, len(b))], want)
	}
}

// refilledFrom is what block 0 reads once disk 2, whose copy with 14 was chosen and served while disk 1 was away, is gone before
// disk 3, which lists the chunk, is refilled, and disk 1 is back with its own 11 at the version of the choice: 0 for no data.
// ms are the members while disk 2 leads, and back those once it is gone. Nobody wrote since the block read 14, so it may read
// as unfound or 14, never 11.
func refilledFrom(t *testing.T, ms, back []Member, full bool, plant func(*replicaPlants)) byte {
	t.Helper()
	c, x, refill := threeMute(t)
	plantAll(c, plant)
	membersInterval(c, 5, ms...)
	wantBlock(t, c, x, "disk 2 leading", 14)
	if _, e := c.table.entry(pg0); !e.Names(1) {
		t.Fatal("the table names disk 1 no more")
	}
	cutOff(c, 2)
	healDisk(c, 1)
	c.s.Partition(0, 1, false)
	c.reps[0].Store().full = full
	refill()
	membersInterval(c, 6, back...)
	c.reps[0].Store().full = full
	c.runFor(20 * RetryAfter)
	st, b := readBlock(c, x)
	if st != StatusOK {
		return 0
	}
	return b[0]
}

// Disk 1 is a member again. With choiceForgotten its copy is chosen, as no up member holding the version knows of the choice.
func TestADiskAwayAtTheChoiceIsNotTakenOnceTheChosenDiskIsGone(t *testing.T) {
	t.Parallel()
	ms, back := []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}, []Member{{Disk: 1}, {Disk: 2, Mark: MarkDown}, {Disk: 3}}
	if got := refilledFrom(t, ms, back, false, func(*replicaPlants) {}); got != 0 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d; want it unfound", got)
	}
	if got := refilledFrom(t, ms, back, false, func(p *replicaPlants) { p.choiceForgotten = true }); got != 11 {
		t.Errorf("choiceForgotten: the block reads %d; the bug reads disk 1's 11", got)
	}
}

// Disk 1 is no member any more when the choice is made: the table names it among the disks the PG left, which recovery reads. With
// sourceForgetsChoice it serves its copy.
func TestAFormerDisksCopyIsNotTakenForTheChosenOne(t *testing.T) {
	t.Parallel()
	ms, back := []Member{{Disk: 2}, {Disk: 3}}, []Member{{Disk: 2, Mark: MarkDown}, {Disk: 3}}
	if got := refilledFrom(t, ms, back, false, func(*replicaPlants) {}); got != 0 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d; want it unfound", got)
	}
	if got := refilledFrom(t, ms, back, false, func(p *replicaPlants) { p.sourceForgetsChoice = true }); got != 11 {
		t.Errorf("sourceForgetsChoice: the block reads %d; the bug reads disk 1's 11", got)
	}
}

// Disk 1 is marked down for a full log, which recovery reads as a source too.
func TestAFullDisksCopyIsNotTakenForTheChosenOne(t *testing.T) {
	t.Parallel()
	ms, back := []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}, []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2, Mark: MarkDown}, {Disk: 3}}
	if got := refilledFrom(t, ms, back, true, func(*replicaPlants) {}); got != 0 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d; want it unfound", got)
	}
	if got := refilledFrom(t, ms, back, true, func(p *replicaPlants) { p.sourceForgetsChoice = true }); got != 11 {
		t.Errorf("sourceForgetsChoice: the block reads %d; the bug reads disk 1's 11", got)
	}
}

// After both give-ups the two copies are the same, and a write of the chunk is acknowledged on both disks, so whoever holds its
// version holds the chunk whole. Disk 2 is away for one interval, in which nobody writes, and is listed for the chunk on its
// return all the same. Disk 1 then dies before the refill, and the acknowledged write is unfound though disk 2 has it.
func TestADiskHoldingAWriteAcknowledgedAfterTheGiveUpKeepsItsCopy(t *testing.T) {
	t.Parallel()
	x, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	c := muteDisks(t, oneChunk, [2]int{2, 0}, upMembers(1, 2), nil)
	giveUpMute(c, false)
	giveUpMute(c, true)
	lostDroppedWrite(c, x, 0, 21)
	lostDroppedWrite(c, other, 0, 22)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	cutOff(c, 2)
	membersInterval(c, 5, Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown})
	wantBlock(t, c, x, "disk 1 alone", 21)
	healDisk(c, 2)
	membersInterval(c, 6, upMembers(1, 2)...)
	if ch := c.listed(1, x); ch.ListedIn != 0 {
		t.Errorf("disk 2 is listed for a chunk it holds at the kept version, written after the give-up: %+v", ch)
	}
	if ch := c.listed(1, other); ch.ListedIn != 0 {
		t.Errorf("disk 2 is listed for a chunk never given up: %+v", ch)
	}
	cutOff(c, 1)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
	membersInterval(c, 7, Member{Disk: 2}, Member{Disk: 1, Mark: MarkDown})
	c.runFor(20 * RetryAfter)
	wantBlock(t, c, other, "the other chunk", 22)
	wantBlock(t, c, x, "disk 2 alone", 21)
}

// Interval 3 was given up for chunk b, which two disks hold at one version with different bytes. Interval 4 takes disk 1's copy
// and lists disk 2, whose log holds the list and the decision's marker in two records. Before its refill disk 2 restarts past
// the lost record of the list alone. It then holds the version, lists nothing and has persisted the newest decision, as disk 1
// has. The next peering must list it again: it answers as lost, and disk 1 does not.
func TestADiskThatLostItsListingIsListedAgain(t *testing.T) {
	h := newRecoveryHarness(t)
	b := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	v := MakeVersion(3, 1)
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, v, 2))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: v}}))
	h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 7, Index: 3}, 0, 1, MakeVersion(4, 1), 9))
	list, marker := -1, -1
	for i, r := range h.records {
		switch e := r.entries[0]; {
		case e.Kind == disklog.EntryMissing && len(r.entries) == 1:
			list = i
		case e.Kind == disklog.EntryDecision && e.Interval == 4:
			marker = i
		}
	}
	if list < 0 || marker != list+1 {
		t.Fatalf("the list lies in record %d, the marker in %d", list, marker)
	}
	x, _ := h.s.Index().Lookup(testPool, b, 0)
	magic, k := string(h.disk.Read(x.Header, 1)[:4]), 0
	var header core.LBA
	for l := x.Header; k < 2; l++ {
		if string(h.disk.Read(l, 1)[:4]) == magic {
			k, header = k+1, l
		}
	}
	disklogtest.RotHeader(h.disk, header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() != h.records[list].lsn {
		t.Fatalf("the store opens with %v, lost LSN %d; want the list's %d", h.s.Err(), h.s.LostLSN(), h.records[list].lsn)
	}
	got, decided := h.peerState(0, 1)
	images := h.s.Images(testPool, 0, 1, got, nil)
	replies := []peerReply{
		{disk: 1, decided: 4, chunks: []ChunkPeer{{Chunk: b, Whole: v, Logged: v}}},
		{disk: 2, decided: decided, lost: h.s.LostPG(testPool, 0, 1), chunks: got, images: images},
	}
	e := &PGEntry{Interval: 5, Activated: 4, Members: upMembers(1, 2), GiveUps: []GiveUp{{Interval: 3, Drop: true, Chunks: []core.ChunkID{b}}}}
	listsB := func(plant replicaPlants) (listed [2]bool) {
		keep(e, replies, nil, nil, plant)
		for i := range listed {
			listed[i] = slices.ContainsFunc(replies[i].list, func(c ChunkVersion) bool { return c.Chunk == b })
		}
		return listed
	}
	if got := listsB(replicaPlants{}); got != [2]bool{false, true} {
		t.Errorf("disks 1 and 2 listed: %v; want disk 2 alone, which answers lost %v, decided %d, %+v", got, replies[1].lost, decided, replies[1].chunks)
	}
	var plant replicaPlants
	plant.lostKeepsChoice = true
	if got := listsB(plant); got != [2]bool{} {
		t.Errorf("lostKeepsChoice: disks 1 and 2 listed: %v; the bug lists neither, so two different copies stay", got)
	}
	replies[0].lost = true
	if got := listsB(replicaPlants{}); got != [2]bool{true, true} {
		t.Errorf("both disks answer lost, and are listed: %v; want both, as neither can say that it holds the copy chosen", got)
	}
}

// Disk 2 holds a version written after the give-up, of which every copy is the same, and was away for the newest decision: it is
// not listed. With givenUpForEver it is.
func TestAGiveUpChoosesNoCopyOfALaterWrite(t *testing.T) {
	ch := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	e := &PGEntry{Interval: 6, Activated: 5, Members: upMembers(1, 2), GiveUps: []GiveUp{{Interval: 3, Drop: true, Chunks: []core.ChunkID{ch}}}}
	for _, tc := range []struct {
		v       uint64
		forEver bool
		listed  int
	}{{MakeVersion(4, 1), false, 0}, {MakeVersion(4, 1), true, 1}, {MakeVersion(3, 1), false, 1}} {
		hold := []ChunkPeer{{Chunk: ch, Whole: tc.v, Logged: tc.v}}
		replies := []peerReply{{disk: 1, decided: 5, chunks: hold}, {disk: 2, decided: 4, chunks: hold}}
		var plant replicaPlants
		plant.givenUpForEver = tc.forEver
		keep(e, replies, nil, nil, plant)
		if len(replies[0].list) != 0 || len(replies[1].list) != tc.listed {
			t.Errorf("version %#x, givenUpForEver %v: disks 1 and 2 listed for %v and %v; want none and %d", tc.v, tc.forEver, replies[0].list, replies[1].list, tc.listed)
		}
	}
}
