package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lostDroppedRun is a PG on disks 2 (its primary), 1 and 3 at min_live 2. Another chunk is acknowledged on all three. Disk 1
// becomes the primary in interval 2, whose decision disk 2 so logs after that chunk's record. It orders Y, a block of 8s,
// whose own write fails, so disks 2 and 3 alone hold it and no client hears of it. The other chunk's record rots on disk 2,
// which restarts past it, the primary restarts, and interval 3 drops Y, which disk 1 lacks.
func lostDroppedRun(t *testing.T, plant func(*replicaPlants)) (*rcluster, core.ChunkID) {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 3
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	c := newRCluster(t, tbl)
	if plant != nil {
		plantAll(c, plant)
	}
	c.conformBegin()
	other, ch := chunkIn(pg0, 1, 1), chunkIn(pg0, 1, 0)
	lostDroppedWrite(c, other, 0, 9)
	members := []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	lostDroppedInterval(c, 2, members...)

	c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	c.write(pg0, ch, 0, bytes.Repeat([]byte{8}, core.BlockSize))
	for c.listed(1, ch).Whole == 0 || c.listed(2, ch).Whole == 0 {
		if !c.step() {
			t.Fatal("disks 2 and 3 never held Y")
		}
	}

	e, ok := c.reps[1].Store().Index().Lookup(testPool, other, 0)
	if !ok || e.Header == 0 {
		t.Fatal("disk 2 maps no record of the other chunk")
	}
	disklogtest.RotHeader(c.s.Node(1).Disk(0), e.Header, 24, 0x10)
	for _, n := range []uint32{0, 1} {
		c.s.Crash(n, func(int, int, core.LBA) bool { return false })
		c.s.Restart(n)
	}
	lostDroppedInterval(c, 3, members...)
	return c, ch
}

// lostDroppedTrace is lostDroppedRun as a run whose trace is kept.
func lostDroppedTrace(t *testing.T, _ bool, plant func(*replicaPlants)) (*rcluster, error) {
	c, _ := lostDroppedRun(t, plant)
	return c, nil
}

func lostDroppedWrite(c *rcluster, ch core.ChunkID, block uint32, fill byte) {
	c.t.Helper()
	id := c.write(pg0, ch, block*core.BlockSize, bytes.Repeat([]byte{fill}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of %ds answered %+v", fill, rp)
	}
	c.settle()
}

// lostDroppedInterval runs interval k of the PG with members until its primary activates it.
func lostDroppedInterval(c *rcluster, k uint32, members ...Member) {
	c.t.Helper()
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.Members = members
	}), true)
	if !c.active() {
		c.t.Fatalf("interval %d did not activate", k)
	}
	c.runFor(3 * RetryAfter)
}

// Interval 3 dropped Y and a client read the chunk without it, so no later read may return Y. Disk 2 holds Y, but claims no
// version of the chunk whole, having restarted past a record lost before its last decision: that is no proof it holds the version 0
// the decision keeps (#386, seed 652249 of the rot run).
func TestAWritePeeringDroppedStaysDroppedOnAMemberPastALostRecord(t *testing.T) {
	c, ch := lostDroppedRun(t, nil)
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 0 {
		t.Fatalf("interval 3 reads Y's block as status %v, byte %d; want the zeros under Y", st, b[:min(1, len(b))])
	}
	lostDroppedInterval(c, 4, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 0 {
		t.Fatalf("interval 4 reads Y's block as status %v, byte %d, after interval 3 read zeros", st, b[:min(1, len(b))])
	}
}

// With lostHoldsZero disk 2 keeps Y, and interval 4 reads it.
func TestLostHoldsZeroBringsADroppedWriteBack(t *testing.T) {
	c, ch := lostDroppedRun(t, func(p *replicaPlants) { p.lostHoldsZero = true })
	lostDroppedInterval(c, 4, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3})
	if st, b := readBlock(c, ch); st != StatusOK || b[0] != 8 {
		t.Fatalf("interval 4 reads Y's block as status %v, byte %v; the bug reads the dropped 8s", st, b[:min(1, len(b))])
	}
}

// The same with a write acknowledged in interval 3 to another block of the chunk: every member then holds the acknowledged
// version whole, and each must hold the same bytes under it, whichever leads next.
func TestAMemberPastALostRecordHoldsNoDroppedWriteUnderAnAcknowledgedOne(t *testing.T) {
	c, ch := lostDroppedRun(t, nil)
	lostDroppedWrite(c, ch, 1, 5)
	for k, lead := range []uint32{2, 1} {
		members := []Member{{Disk: lead}, {Disk: 3 - lead}, {Disk: 3}}
		lostDroppedInterval(c, uint32(4+k), members...)
		if got := c.readNow(pg0, ch, core.BlockSize, core.BlockSize); got[0] != 5 {
			t.Fatalf("disk %d leading, the acknowledged block reads %d", lead, got[0])
		}
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 0 {
			t.Fatalf("disk %d leading, Y's block reads as status %v, byte %d; want the zeros under Y", lead, st, b[:min(1, len(b))])
		}
	}
}
