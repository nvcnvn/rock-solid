package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// leaderTable is the table the leader makes of c's, from every report and ask the nodes sent it, on three disks up.
func (c unfoundRig) leaderTable() Table {
	c.t.Helper()
	in := Inputs{Pools: []PoolInputs{{ID: testPool, Pool: Pool{Replicas: 2, MinLive: 2, PGCount: 1, Overcommit: true}}}}
	for d := uint32(1); d <= 3; d++ {
		in.Pools[0].Disks = append(in.Pools[0].Disks, Disk{ID: d, Node: d, Blocks: 1 << 30})
	}
	for _, a := range c.asks {
		in.Asks = append(in.Asks, PGInterval{PG: a.PG, Interval: a.Interval})
	}
	for _, a := range c.activations {
		in.Activations = append(in.Activations, PGInterval{PG: a.PG, Interval: a.Interval})
	}
	for _, r := range c.recovered {
		in.Recovered = append(in.Recovered, PGInterval{PG: r.PG, Interval: r.Interval})
	}
	t, _, _ := Next(&c.table, &in)
	return t
}

// The orders of TestAWriteBothMembersLostAfterTheMoveIsNotReadAsOlder, its report late, and of
// TestAWriteTheMembersLostInTurnAfterTheMoveIsUnfound: the leader has the recovered report of interval 2 beside the ask to end it.
func TestReviewALeaderThatHeardTheAskKeepsTheDiskThePGLeft(t *testing.T) {
	t.Parallel()
	for _, lost := range [][]uint32{{1, 2}, {1}, {2}} {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.withoutDisk3(2)
		for _, d := range lost {
			c.loseTop(d, c.top(d, c.ch))
		}
		c.restart(lost...)
		c.runFor(3 * RetryAfter)
		if !slices.ContainsFunc(c.asks, func(f PGFields) bool { return f.PG == pg0 && f.Interval == 2 }) || len(c.recovered) == 0 {
			t.Fatalf("disks %v lost Y: asks %+v, recovered %+v", lost, c.asks, c.recovered)
		}
		leader, helper := c.leaderTable(), c.next(func(t *Table) { setInterval(t, pg0, 3) })
		_, l := leader.entry(pg0)
		_, h := helper.entry(pg0)
		t.Logf("disks %v lost Y: the leader's table %+v, the test's %+v", lost, *l, *h)
		if l.Interval != 3 || !l.Names(3) || h.Names(3) {
			t.Errorf("disks %v lost Y: the leader's table names disk 3 %v, the test's %v", lost, l.Names(3), h.Names(3))
		}
	}
}

// The order of TestAWriteTheMembersLostInTurnAfterTheMoveIsUnfound under the leader's tables: the write is read from disk 3.
func TestReviewAWriteLostInTurnAfterTheMoveIsReadUnderTheLeadersTables(t *testing.T) {
	t.Parallel()
	for first := uint32(1); first <= 2; first++ {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		c.withoutDisk3(2)
		step := func(k uint32) {
			tbl := c.leaderTable()
			if _, e := tbl.entry(pg0); e.Interval != k || !slices.Equal(e.Members, []Member{{Disk: 1}, {Disk: 2}}) && !slices.Equal(e.Members, []Member{{Disk: 2}, {Disk: 1}}) {
				t.Fatalf("the leader's table: %+v", *e)
			}
			c.publish(tbl, false)
			for i := 0; i < 1_000_000 && !c.active() && c.step(); i++ {
			}
			c.runFor(3 * RetryAfter)
		}
		lose := func(d uint32) {
			c.loseTop(d, c.top(d, c.ch))
			c.restart(d)
			c.runFor(3 * RetryAfter)
		}
		noRecovery := func(on bool) {
			for _, r := range c.reps {
				r.plant.noRecovery = on
			}
		}
		lose(first)
		noRecovery(true)
		step(3)
		lose(3 - first)
		noRecovery(false)
		step(4)
		_, e := c.table.entry(pg0)
		st, b := readBlock(c.rcluster, c.ch)
		t.Logf("disk %d lost Y first: status %v, byte %#x, table %+v", first, st, b[:min(1, len(b))], *e)
		if st != StatusOK || b[0] != 8 {
			t.Errorf("disk %d lost Y first: the chunk reads as status %v, byte %#x", first, st, b[:min(1, len(b))])
		}
	}
}

// Y, over block 0, and Z, over block 1, are acknowledged on every disk. Disks 1 and 2 restart past Y's lost record and disk 3, which
// the PG left, past Z's, the losses of review_r.tla in another order: no disk can prove Z over Y, and the chunk is unfound.
func TestReviewAWriteNoDiskCanProveIsUnfound(t *testing.T) {
	t.Parallel()
	for first := uint32(1); first <= 2; first++ {
		c := formerLostRig(t)
		c.acked(c.ch, 8)
		id := c.write(pg0, c.ch, core.BlockSize, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("Z answered %+v", rp)
		}
		c.settle()
		z, ok := c.reps[2].Store().Index().Lookup(testPool, c.ch, 1)
		if !ok {
			t.Fatal("disk 3 maps no record of Z")
		}
		c.loseTop(3, z)
		c.restart(3)
		c.loseBothMembers(2, first)
		if st, b := readBlock(c.rcluster, c.ch); st != StatusUnfound {
			t.Errorf("disk %d lost Y first: the chunk reads as status %v, byte %#x", first, st, b[:min(1, len(b))])
		}
	}
}
