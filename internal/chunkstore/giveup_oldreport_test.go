package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// A give-up is made from the primary's latest report, which can be older than the recovery that found a chunk it names
// unfound and than a write of it acknowledged since. Every member then keeps that write: the old primary dies as they
// adopt the give-up.
func TestAGiveUpFromAnOldReportKeepsAWriteAcknowledgedSince(t *testing.T) {
	t.Parallel()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 3
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	c := newRCluster(t, tbl)
	ch := chunkIn(pg0, 1, 0)
	id := c.write(pg0, ch, 0, slices.Repeat([]byte{8}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write answered %+v", rp)
	}
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		g := GiveUp{Interval: e.Interval, Drop: true, Chunks: []core.ChunkID{ch}}
		setInterval(t, pg0, e.Interval+1)
		_, e = t.entry(pg0)
		e.GiveUps = []GiveUp{g}
		e.Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 1, Mark: MarkDown}}
	}), false)
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.untilActive()
	st, b := readBlock(c, ch)
	for end := c.s.Time() + lease.DefaultConfig.Lease; st == StatusRefused && c.s.Time() < end; st, b = readBlock(c, ch) {
		c.runFor(10_000)
	}
	if st != StatusOK || b[0] != 8 {
		t.Fatalf("after the give-up the block reads status %v byte %d; want the 8s acknowledged", st, b[:min(1, len(b))])
	}
}
