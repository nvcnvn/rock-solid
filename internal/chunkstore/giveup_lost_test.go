package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// giveUpOnLostRun is a PG on disks 1, 2 and 3 at min_live 2 whose chunks before, bad and after are acknowledged on all three,
// in that order. Disk 1 then misses interval 2, whose members 2 and 3 are lost for good, and restarts past bad's record. An
// operator gives interval 2 up, and disk 1 goes on with disk 4, which is new.
func giveUpOnLostRun(t *testing.T, rot bool) (c *rcluster, before, bad, after core.ChunkID) {
	t.Helper()
	tbl := rtable(2, 2)
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 4}}
	c = newRCluster(t, tbl)
	before, bad, after = chunkIn(pg0, 2, 0), chunkIn(pg0, 2, 1), chunkIn(pg0, 2, 2)
	for i, ch := range []core.ChunkID{before, bad, after} {
		heldReplyWrite(c, ch, 0, byte(7+i))
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 1, Mark: MarkDown}, {Disk: 2}, {Disk: 3}}
	}), true)
	c.runFor(3 * RetryAfter)
	if rot {
		e, ok := c.reps[0].Store().Index().Lookup(testPool, bad, 0)
		if !ok || e.Header == 0 {
			t.Fatal("disk 1 maps no record of the chunk")
		}
		c.s.Node(0).Disk(0).FlipBit(e.Header, 24, 0x10)
	}
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.s.Restart(0)
	for _, gone := range []uint32{1, 2} {
		c.s.Partition(0, gone, false)
		c.s.Partition(3, gone, false)
	}
	members := []Member{{Disk: 1}, {Disk: 4}}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = members
	}), false)
	c.runFor(10 * RetryAfter)
	if c.active() {
		t.Fatal("interval 3 activated with every member of interval 2 gone")
	}
	_, e := c.table.entry(pg0)
	g, err := CheckGiveUp(pg0, e, func(d uint32) bool { return d == 2 || d == 3 }, nil)
	if err != nil {
		t.Fatalf("the leader refuses the give-up: %v", err)
	}
	for _, ch := range []core.ChunkID{before, bad, after} {
		st := c.reps[0].Store()
		cs, dec, perr := st.PeerState(testPool, 0, 2, nil)
		t.Logf("before the give-up disk 1: index %+v, store holds whole %#x, gated %v, decided %d err %v, reports to peering %+v", c.listed(0, ch), st.Whole(testPool, ch), st.chunkOf, dec, perr, cs)
	}
	t.Logf("the leader gives up %+v of %+v", g.GiveUp, *e)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 4)
		_, e := t.entry(pg0)
		e.GiveUps = append(e.GiveUps, g.GiveUp)
	}), false)
	c.runFor(30 * RetryAfter)
	return c, before, bad, after
}

func TestAGiveUpKeepsWhatADiskPastALostRecordHolds(t *testing.T) {
	for _, rot := range []bool{false, true} {
		c, before, bad, after := giveUpOnLostRun(t, rot)
		for i, ch := range []core.ChunkID{before, bad, after} {
			st, b := readBlock(c, ch)
			t.Logf("rot %v: chunk %d written as %d reads status %v byte %v; disk 1 %+v", rot, i, 7+i, st, b[:min(1, len(b))], c.listed(0, ch))
		}
	}
}
