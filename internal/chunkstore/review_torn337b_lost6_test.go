package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A power cut tears the write of b's version 2, in the last record, behind a record whose header rotted: the header that proves the
// loss is the torn write's own, so the write is taken for whole (#337). Whether the disk then says that it holds version 2 whole.
func TestATornWriteBehindALostRecordIsNotProvenWhole(t *testing.T) {
	h := newRecoveryHarness(t)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.numbered(a, 0, 1, MakeVersion(3, 1), 2))
	h.sync(h.numbered(b, 0, 1, MakeVersion(3, 2), 3))
	x, _ := h.s.Index().Lookup(testPool, a, 0)
	y, _ := h.s.Index().Lookup(testPool, b, 0)
	h.disk.FlipBit(x.Header, 60, 1)
	h.disk.FlipBit(y.LBA, 60, 1) // the block never landed
	h.oracle = nil               // the log gives the torn round's LSN out again
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("opens with %v, lost %d", h.s.Err(), h.s.LostLSN())
	}
	got, _ := h.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == b && p.Whole == MakeVersion(3, 2) {
			t.Errorf("the disk reports the torn version whole: %+v", p)
		}
	}
}

// The same on two disks at min_live 1, the torn write never acknowledged and on disk 1 alone, and disk 2 past a lost record of another
// chunk: disk 2 holds the last acknowledged write whole and proves it.
func TestAGiveUpPrefersAProvenAcknowledgedCopyToATornOne(t *testing.T) {
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = upMembers(1, 2)
	c := newRCluster(t, tbl)
	b, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	lostDroppedWrite(c, b, 0, 7)
	lostDroppedWrite(c, other, 0, 9)
	var heads [2]core.LBA
	for d := range heads {
		e, _ := c.reps[d].Store().Index().Lookup(testPool, other, 0)
		heads[d] = e.Header
	}
	c.s.Node(1).Disk(0).Hang(true)
	was := c.listed(0, b).Whole
	c.write(pg0, b, 0, fill(core.BlockSize, 8))
	for c.reps[0].Store().Newest(testPool, b) == was || !c.reps[0].Store().itemsDurable(b) {
		if !c.step() {
			t.Fatal("disk 1 never logged the write")
		}
	}
	at := c.reps[0].Store().pendingData(b)
	disk := c.s.Node(0).Disk(0)
	for d := range uint32(2) {
		c.s.Crash(d, func(int, int, core.LBA) bool { return false })
		c.s.Node(d).Disk(0).Hang(false)
	}
	disk.FlipBit(at, 60, 1)
	for d := range uint32(2) {
		c.s.Node(d).Disk(0).FlipBit(heads[d], 24, 0x10)
		c.s.Restart(d)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Activated = 1
	}), false)
	c.runFor(60 * RetryAfter)
	for d := range 2 {
		got, dec, _ := c.reps[d].Store().PeerState(testPool, 0, 1, nil)
		t.Logf("disk %d lost %d decided %d: %+v", d+1, c.reps[d].Store().LostLSN(), dec, got)
	}
	for n := range 3 {
		giveUpMute(c, n > 0)
		if n == 2 { // the operator has disk 2 lead
			_, e := c.table.entry(pg0)
			lostDroppedInterval(c, e.Interval+1, upMembers(2, 1)...)
			giveUpMute(c, true)
		}
		st, by := readBlock(c, b)
		t.Logf("after give-up %d: status %v, %v; copies %d %d", n+1, st, by[:min(1, len(by))], copyByte(c, 0, b, 0), copyByte(c, 1, b, 0))
		if st != StatusOK || by[0] != 7 && by[0] != 8 {
			t.Errorf("after give-up %d the acknowledged 7, which disk 2 holds and proves, reads as status %v", n+1, st)
		}
	}
}

func (s *Store) itemsDurable(c core.ChunkID) bool {
	ci, ok := s.chunkOf[PoolChunk{testPool, c}]
	if !ok || len(s.chunks[ci].pending) == 0 {
		return false
	}
	for _, oi := range s.chunks[ci].pending {
		if slices.ContainsFunc(s.ops[oi].items, func(it item) bool { return it.state != itemDurable }) {
			return false
		}
	}
	return true
}

func (s *Store) pendingData(c core.ChunkID) core.LBA {
	p := s.chunks[s.chunkOf[PoolChunk{testPool, c}]].pending
	for _, it := range s.ops[p[len(p)-1]].items {
		if it.entry.Kind == disklog.EntryWrite {
			return it.lba + core.LBA(it.headerBlocks) + core.LBA(it.payload/core.BlockSize)
		}
	}
	return 0
}
