package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// A write of more blocks than a record holds goes out behind another chunk's write in one round, so the entry naming its writer
// closes one record and its first blocks open the next. That next record alone is lost. The writer's entry says nothing of the
// blocks, so the disk must not report the chunk whole.
func TestADiskThatLostTheFirstBlocksOfAWriteDoubtsIt(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.persist(0, 1, 3, nil))
	x := h.numbered(a, 0, 25, MakeVersion(3, 1), 1)
	h.sync(h.numbered(b, 0, 16, MakeVersion(3, 1), 2))
	h.ok(x)
	first, _ := h.s.Index().Lookup(testPool, b, 0)
	rest, _ := h.s.Index().Lookup(testPool, b, 15)
	alone := false
	for _, r := range h.records {
		if n := len(r.entries); r.entries[n-1].Kind == disklog.EntryWriter && r.entries[n-1].Chunk == b {
			alone = true
		}
	}
	if !alone || first.Header == rest.Header {
		t.Fatalf("the write's entries lie otherwise: writer alone %v, blocks 0 and 15 in %d and %d", alone, first.Header, rest.Header)
	}
	h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 7, Index: 3}, 0, 1, MakeVersion(3, 1), 9))
	disklogtest.RotHeader(h.disk, first.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", h.s.Err(), h.s.LostLSN())
	}
	got, _ := h.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == b && p.Whole != 0 {
			t.Errorf("the disk lost blocks 0 to 13 of the chunk's one write and reports it whole: %+v", p)
		}
	}
}

// A write from block 0 on goes out over the end of a record, its writer's entry closing one and its blocks in the next, after the
// lost record of another chunk. No block comes before block 0, so the disk reports the chunk whole.
func TestAWriteFromBlockZeroIsWholeThoughItsWriterLiesApart(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	a, b, c := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}, core.ChunkID{Volume: 1, Inode: 7, Index: 3}
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(c, 0, 1, MakeVersion(3, 1), 9))
	x := h.numbered(a, 0, 25, MakeVersion(3, 1), 1)
	h.sync(h.numbered(b, 0, 16, MakeVersion(3, 1), 2))
	h.ok(x)
	if !slices.ContainsFunc(h.records, func(r writtenRecord) bool {
		e := r.entries[len(r.entries)-1]
		return e.Kind == disklog.EntryWriter && e.Chunk == b
	}) {
		t.Fatal("the writer's entry of the write shares a record with its first blocks")
	}
	lost, _ := h.s.Index().Lookup(testPool, c, 0)
	disklogtest.RotHeader(h.disk, lost.Header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", h.s.Err(), h.s.LostLSN())
	}
	got, _ := h.peerState(0, 1)
	if !slices.ContainsFunc(got, func(p ChunkPeer) bool { return p.Chunk == b && p.Whole == MakeVersion(3, 1) }) {
		t.Errorf("the disk holds the write whole and reports %+v", got)
	}
}

// sharedRounds writes chunk x whole on every member over an older write of block 0, among writes of other chunks that
// share its rounds, all acknowledged, then a chunk after it. It returns the header of disk d's record of block b of ch.
func sharedRounds(t *testing.T, c *rcluster, x, last core.ChunkID) (header func(d int, ch core.ChunkID, b uint16) core.LBA) {
	t.Helper()
	lostDroppedWrite(c, x, 0, 5)
	var ids []core.RequestID
	for i := range uint32(48) {
		ids = append(ids, c.write(pg0, chunkIn(pg0, 1, 1+i), 0, bytes.Repeat([]byte{7}, 13*core.BlockSize)))
		if i == 24 {
			ids = append(ids, c.write(pg0, x, 0, bytes.Repeat([]byte{8}, core.ChunkSize)))
		}
	}
	for _, id := range ids {
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("a write answered %+v", rp)
		}
	}
	c.settle()
	lostDroppedWrite(c, last, 0, 9)
	lostDroppedWrite(c, chunkIn(pg0, 1, 61), 0, 9)
	return func(d int, ch core.ChunkID, b uint16) core.LBA {
		e, ok := c.reps[d].Store().Index().Lookup(testPool, ch, b)
		if !ok || e.Header == 0 {
			t.Fatalf("disk %d maps no record of block %d", d+1, b)
		}
		return e.Header
	}
}

func restartPastHeader(c *rcluster, d int, header core.LBA) {
	disklogtest.RotHeader(c.s.Node(uint32(d)).Disk(0), header, 24, 0x10)
	c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return true })
	c.s.Restart(uint32(d))
}

// One bad sector on one of three disks, and nothing given up: disk 1 restarts past the record of the first blocks of an
// acknowledged write. Disks 2 and 3 hold the write, so disk 1 is to be refilled before anyone reads its copy.
func TestADiskThatLostPartOfAWriteIsRefilledBeforeItServes(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	x, last := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 60)
	header := sharedRounds(t, c, x, last)
	restartPastHeader(c, 0, header(0, x, 0))
	lostDroppedInterval(c, 2, upMembers(1, 2, 3)...)
	c.runFor(60 * RetryAfter)
	st, b := readBlock(c, x)
	if st == StatusOK && b[0] != 8 {
		t.Errorf("block 0 reads %d with no error from disk 1; the acknowledged write put 8 there, and disks 2 and 3 hold %d and %d", b[0], copyByte(c, 1, x, 0), copyByte(c, 2, x, 0))
	}
}

// Two disks, a write of a whole chunk acknowledged on both. Disk 1 loses the record of its first blocks, disk 2 a record of
// a third chunk. The PG stops, and an operator gives it up once. No second give-up takes a copy as it is, so the write reads
// whole, or as unfound.
func TestAnAcknowledgedWriteIsNotServedInPartAfterOneGiveUp(t *testing.T) {
	t.Parallel()
	tbl := rtable(1, 1)
	tbl.Pools[0].Replicas = 2
	tbl.Pools[0].PGs[0].Members = upMembers(1, 2)
	c := newRCluster(t, tbl)
	x, last := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 60)
	header := sharedRounds(t, c, x, last)
	restartPastHeader(c, 0, header(0, x, 0))
	restartPastHeader(c, 1, header(1, last, 0))
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Activated = 1
	}), false)
	c.runFor(60 * RetryAfter)
	giveUpMute(c, false)
	if st, b := readBlock(c, x); st == StatusOK && b[0] != 8 {
		t.Errorf("block 0 reads %d with no error; the acknowledged write put 8 there, and disk 2 has it: %d", b[0], copyByte(c, 1, x, 0))
	}
}
