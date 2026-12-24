package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// reviewMute is PG 0 on disks 1, 2 and 3 with oneChunk's writes acknowledged on each; disk 1 lost the record of 14, disks 2
// and 3 that of 11. A first give-up left the chunk unfound, and a second one takes one copy, while disk 1 is cut off. Until
// refill is called no refill has reached the chunk.
func reviewMute(t *testing.T) (c *rcluster, x core.ChunkID, refill func()) {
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
		c.s.Node(uint32(d)).Disk(0).FlipBit(at[d][k], 24, 0x10)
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

func reviewHeal(c *rcluster, disk uint32) {
	for n := range uint32(len(c.reps)) {
		if n != disk-1 {
			c.s.Heal(n, disk-1)
		}
	}
}

func reviewInterval(c *rcluster, k uint32, ms ...Member) {
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		was := *e
		left := leftBehind(e.Left, &was, ms, placementPlants{})
		setInterval(t, pg0, k)
		e.Members, e.Left = ms, left
	}), true)
	c.runFor(3 * RetryAfter)
}

func reviewReads(t *testing.T, c *rcluster, x core.ChunkID, when string, want byte) {
	t.Helper()
	if st, b := readBlock(c, x); st != StatusOK || b[0] != want {
		t.Fatalf("%s: block 0 reads as status %v, byte %v; want %d", when, st, b[:min(1, len(b))], want)
	}
}

// Disk 2's copy, with 14, is chosen and served while disk 1 is away. Disk 2 dies before disk 3, which lists the chunk, is
// refilled, and disk 1 comes back with the version of the choice and its own 11. Nobody wrote since the block read 14, so it
// may read as unfound or 14, never 11.
func TestReviewADiskAwayAtTheChoiceIsNotTakenOnceTheChosenDiskIsGone(t *testing.T) {
	c, x, refill := reviewMute(t)
	reviewInterval(c, 5, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3})
	reviewReads(t, c, x, "disk 2 leading", 14)
	cutOff(c, 2)
	reviewHeal(c, 1)
	c.s.Partition(0, 1, false)
	refill()
	reviewInterval(c, 6, Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})
	c.runFor(20 * RetryAfter)
	if st, b := readBlock(c, x); st == StatusOK && b[0] != 14 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d", b[0])
	}
}

// The same, but disk 1 is no member any more when the choice is made: the table names it among the disks the PG left. Once disk
// 2 is gone no member has the chunk, and recovery reads it from disk 1.
func TestReviewAFormerDisksCopyIsNotTakenForTheChosenOne(t *testing.T) {
	c, x, refill := reviewMute(t)
	reviewInterval(c, 5, Member{Disk: 2}, Member{Disk: 3})
	reviewReads(t, c, x, "disk 2 leading", 14)
	if _, e := c.table.entry(pg0); !e.Names(1) {
		t.Fatal("the table names disk 1 no more")
	}
	cutOff(c, 2)
	reviewHeal(c, 1)
	c.s.Partition(0, 1, false)
	refill()
	reviewInterval(c, 6, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})
	c.runFor(20 * RetryAfter)
	if st, b := readBlock(c, x); st == StatusOK && b[0] != 14 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d", b[0])
	}
}

// After both give-ups the two copies are the same, and a write of the chunk is acknowledged on both disks, so whoever holds its
// version holds the chunk whole. Disk 2 is away for one interval, in which nobody writes, and is listed for the chunk on its
// return all the same. Disk 1 then dies before the refill, and the acknowledged write is unfound though disk 2 has it.
func TestReviewADiskHoldingAWriteAcknowledgedAfterTheGiveUpKeepsItsCopy(t *testing.T) {
	x, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	c := muteDisks(t, oneChunk, [2]int{2, 0}, upMembers(1, 2), nil)
	giveUpMute(c, false)
	giveUpMute(c, true)
	lostDroppedWrite(c, x, 0, 21)
	lostDroppedWrite(c, other, 0, 22)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = true })
	cutOff(c, 2)
	reviewInterval(c, 5, Member{Disk: 1}, Member{Disk: 2, Mark: MarkDown})
	reviewReads(t, c, x, "disk 1 alone", 21)
	reviewHeal(c, 2)
	reviewInterval(c, 6, upMembers(1, 2)...)
	if ch := c.listed(1, x); ch.ListedIn != 0 {
		t.Errorf("disk 2 is listed for a chunk it holds at the kept version, written after the give-up: %+v", ch)
	}
	if ch := c.listed(1, other); ch.ListedIn != 0 {
		t.Errorf("disk 2 is listed for a chunk never given up: %+v", ch)
	}
	cutOff(c, 1)
	plantAll(c, func(p *replicaPlants) { p.noRecovery = false })
	reviewInterval(c, 7, Member{Disk: 2}, Member{Disk: 1, Mark: MarkDown})
	c.runFor(20 * RetryAfter)
	reviewReads(t, c, other, "the other chunk", 22)
	reviewReads(t, c, x, "disk 2 alone", 21)
}

// Disk 1 is marked down for a full log when disk 2's copy is chosen. A member down so is read as a source, by version alone:
// once disk 2 is gone, disk 3 is refilled with disk 1's 11.
func TestReviewAFullDisksCopyIsNotTakenForTheChosenOne(t *testing.T) {
	c, x, refill := reviewMute(t)
	reviewInterval(c, 5, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2}, Member{Disk: 3})
	reviewReads(t, c, x, "disk 2 leading", 14)
	cutOff(c, 2)
	reviewHeal(c, 1)
	c.s.Partition(0, 1, false)
	c.reps[0].Store().full = true
	refill()
	reviewInterval(c, 6, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2, Mark: MarkDown}, Member{Disk: 3})
	c.reps[0].Store().full = true
	c.runFor(20 * RetryAfter)
	if st, b := readBlock(c, x); st == StatusOK && b[0] != 14 {
		t.Errorf("the block read 14, nobody wrote, and it reads %d", b[0])
	}
}
