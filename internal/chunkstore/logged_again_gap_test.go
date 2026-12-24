package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// loggedAgainInPart is an undecided write of z in a record for its writer's entry and one for each of its parts, that the store
// logged again but for the last part, with a checkpoint past the first records of the others. It returns the write's
// items. As many other writes as before says go ahead of it, so that its last part takes a later round than the part before.
func loggedAgainInPart(t *testing.T, before, parts int) (*relogRun, []item) {
	t.Helper()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	for range before {
		r.other()
	}
	r.put(0, uint16(parts)*r.s.maxWrite, 1)
	v := r.s.Newest(testPool, r.z)
	last := len(r.items(v)) - 1
	was := r.items(v)[last].lsn
	r.agePastWindow(v, last-1)
	r.settle()
	r.checkpoint()
	its := r.items(v)
	if last != parts || its[last].lsn != was || its[last-1].lsn < was {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	return r, its
}

// reportsNotWhole fails the test when the store, restarted past a lost record, reports z whole.
func (r *relogRun) reportsNotWhole(lost *item) {
	r.t.Helper()
	if p := r.reportPastLoss(); p.Whole != 0 {
		r.t.Errorf("the disk lost blocks %d to %d of the chunk's one write and reports it whole: %+v", lost.entry.First, lost.entry.First+lost.entry.Count-1, p)
	}
}

// The new record of the middle part rots. No record after it names the chunk, but the parts left have a gap.
func TestAMiddlePartLoggedAgainAndLostIsNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 0, 3)
	disklogtest.RotHeader(r.disk, its[2].lba, 60, 1)
	r.reportsNotWhole(&its[2])
}

// The new record of the first blocks rots instead. What is left is the last part, and only the writer's entry,
// logged again and so past it, tells that the write began earlier.
func TestTheFirstBlocksLoggedAgainAndLostAreNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 16, 2)
	disklogtest.RotHeader(r.disk, its[1].lba, 60, 1)
	r.reportsNotWhole(&its[1])
}

// The new record of the writer's entry rots, but a restart finds its first record, so nothing is missing. From then on the store
// logs the writer, the later parts and then the first blocks again. Their record rots too: the writer lies before the parts left.
func TestTheFirstBlocksLoggedAgainAfterTheRestAndLostAreNotWhole(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, 3*r.s.maxWrite, 1)
	v := r.s.Newest(testPool, r.z)
	first := r.items(v)[0].lsn
	r.s.checkpointing = true // no checkpoint ends between the two entries logged again and the restart
	r.agePastWindow(v, 1)
	r.queue = r.queue[:0] // the crash comes before the next part is logged again
	its := r.items(v)
	if its[0].lsn == first || its[1].lsn < its[0].lsn || its[2].lsn > its[0].lsn {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	disklogtest.RotHeader(r.disk, its[0].lba, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	r.agePastWindow(v, 1)
	r.settle()
	r.checkpoint()
	blocks := r.items(v)[1]
	disklogtest.RotHeader(r.disk, blocks.lba, 60, 1)
	r.reportsNotWhole(&blocks)
}

// The writer's entry alone was logged again, so it lies past every block of the write, which starts the chunk. A later record of another
// chunk is lost. No block is missing before block 0, and the disk reports the write whole.
func TestAWriteFromBlockZeroWhoseWriterWasLoggedAgainIsWhole(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, 3*r.s.maxWrite, 1)
	v := r.s.Newest(testPool, r.z)
	r.agePastWindow(v, 0)
	r.queue = r.queue[:0]
	if its := r.items(v); its[0].lsn < its[3].lsn {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	if p := r.reportPastALaterLoss(); p.Whole != v {
		t.Errorf("the disk holds the chunk's one write whole and reports %+v", p)
	}
}

// A middle part is lost as above, and the PG's next decision keeps the write and is logged before the restart: its replay maps the parts left.
func TestAMiddlePartLostBeforeTheDecisionThatKeptItIsNotWhole(t *testing.T) {
	t.Parallel()
	r, its := loggedAgainInPart(t, 0, 3)
	middle := its[2]
	r.decide()
	disklogtest.RotHeader(r.disk, middle.lba, 60, 1)
	r.reportsNotWhole(&middle)
}

// Every entry of a write that starts past block 0 was logged again, each in a record of its own, and a later record of another
// chunk is lost. Nothing of the write can have been in it, so the disk reports it whole.
func TestAWriteLoggedAgainInFullIsWholePastALaterLostRecord(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(8, uint16(2*r.s.maxWrite), 1)
	v := r.s.Newest(testPool, r.z)
	r.agePastWindow(v, len(r.items(v))-1)
	r.settle()
	if its := r.items(v); its[1].lsn <= its[0].lsn || its[1].entry.First == 0 {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	if p := r.reportPastALaterLoss(); p.Whole != v {
		t.Errorf("the disk holds the chunk's one write whole and reports %+v", p)
	}
}

// reportPastALaterLoss loses the record of a write of another chunk logged after all of z's, and returns what the store then reports of z.
func (r *relogRun) reportPastALaterLoss() ChunkPeer {
	r.t.Helper()
	r.other()
	r.settle()
	x, ok := r.s.Index().Lookup(testPool, chunk(1), uint16(r.n%16*4))
	if !ok || x.Header == 0 {
		r.t.Fatal("no record of another chunk to lose")
	}
	disklogtest.RotHeader(r.disk, x.Header, 60, 1)
	return r.reportPastLoss()
}

// reportPastLoss restarts the store past a lost record and returns what it reports of z.
func (r *relogRun) reportPastLoss() ChunkPeer {
	r.t.Helper()
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		r.t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	for _, p := range got {
		if p.Chunk == r.z {
			return p
		}
	}
	r.t.Fatal("the disk reports nothing of the chunk")
	return ChunkPeer{}
}

// A checkpoint maps the chunk's writes, but another chunk's undecided write keeps the replay point before them, so a restart reads
// them again. A later record is lost. The index holds the chunk whole, so the disk reports it whole.
func TestAChunkTheCheckpointMapsWholeIsWholePastALaterLostRecord(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	for v := range byte(3) {
		r.put(uint16(8*v), 4, v+1)
	}
	newest := r.s.Newest(testPool, r.z)
	r.commitAll()
	r.checkpoint()
	if p := r.reportPastALaterLoss(); p.Whole != newest || p.Doubt != 0 {
		t.Errorf("the disk holds version %#x whole and reports %+v", newest, p)
	}
}

// The last part of the chunk's newest write is lost, and nothing after it names the chunk. The disk reports the version before it whole.
func TestAWriteWithoutItsEndLeavesTheVersionBeforeWhole(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, 4, 1)
	before := r.s.Newest(testPool, r.z)
	r.put(0, 2*r.s.maxWrite, 2)
	newest := r.s.Newest(testPool, r.z)
	its := r.items(newest)
	end := its[len(its)-1]
	if !end.entry.Last || end.lsn == its[len(its)-2].lsn {
		t.Fatalf("the write's entries lie otherwise: %+v", its)
	}
	for range 4 {
		r.other()
		r.settle()
	}
	disklogtest.RotHeader(r.disk, end.lba, 60, 1)
	if p := r.reportPastLoss(); p.Whole != before || p.Logged != newest || p.Doubt != 0 {
		t.Errorf("the disk holds version %#x whole and part of %#x, and reports %+v", before, newest, p)
	}
}

// The older of the chunk's two writes was logged again, its end last of all, and that record rots. No record after it names the chunk,
// and the newer write is there in full, but over the older one's gap: the disk reports nothing whole and the newer version in doubt.
func TestAWriteWithoutItsEndUnderANewerOneLeavesTheChunkInDoubt(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t)
	r.inv.Off(invAcked)
	r.replayFrom()
	r.put(0, 2*r.s.maxWrite, 1)
	older := r.s.Newest(testPool, r.z)
	r.half()
	r.put(0, 1, 2)
	newer := r.s.Newest(testPool, r.z)
	last := len(r.items(older)) - 1
	r.agePastWindow(older, last)
	r.settle()
	r.checkpoint()
	its, above := r.items(older), r.items(newer)
	end := its[last]
	if !end.entry.Last || end.lsn <= its[last-1].lsn || end.lsn <= above[len(above)-1].lsn {
		t.Fatalf("the writes' entries lie otherwise: %+v, %+v", its, above)
	}
	disklogtest.RotHeader(r.disk, end.lba, 60, 1)
	if p := r.reportPastLoss(); p.Whole != 0 || p.Doubt != newer {
		t.Errorf("the disk lost the end of %#x and reports %+v", older, p)
	}
}

// A real image names every block of the chunk, written or a hole, but those an earlier write of the interval covers. The disk takes write
// 2.1 of blocks 0 to 9, a refill of the rest under 2.1, and write 2.2 of block 5, which a checkpoint maps while another chunk's undecided
// write, logged before the refill (kept) or before 2.1, has the replay start there. 2.2's record rots. The refill alone does not take block 5
// back, so the disk calls 2.1 whole only if the replay has 2.1 too.
func TestARefillPastWhichALaterWriteWasLostHoldsWhatItReports(t *testing.T) {
	t.Parallel()
	for _, mapped := range []bool{false, true} {
		r := newRelogRun(t, ChunkVersion{Chunk: chunk(3), Version: MakeVersion(1, 9)})
		for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
			r.inv.Off(i)
		}
		if !mapped {
			r.replayFrom()
		}
		r.sync(r.memberWrite(r.z, 0, 10, MakeVersion(2, 1), 1))
		if mapped {
			r.replayFrom()
		}
		var holes []uint16
		for b := uint16(10); b < core.BlocksPerChunk; b++ {
			holes = append(holes, b)
		}
		r.sync(r.recoverWrite(Request{Pool: testPool, Chunk: r.z, Interval: 2, HasVer: true, Ver: MakeVersion(2, 1), Buf: recoveryBuf(r.harness, nil, holes...)}))
		r.sync(r.memberWrite(r.z, 5, 1, MakeVersion(2, 2), 2))
		e, _ := r.s.Index().Lookup(testPool, r.z, 5)
		r.checkpoint()
		disklogtest.RotHeader(r.disk, e.Header, 60, 1)
		restart(r.harness)
		if r.s.Err() != nil || r.s.LostLSN() == 0 {
			t.Fatalf("mapped %v: the store opens with %v, lost LSN %d", mapped, r.s.Err(), r.s.LostLSN())
		}
		got, _ := r.peerState(0, 1)
		k := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == r.z })
		t.Logf("mapped %v: %+v", mapped, got[k])
		if k < 0 || got[k].Whole == 0 || got[k].Doubt != 0 {
			continue
		}
		r.sync(r.persist(0, 1, 3, nil))
		r.settleChunk(r.z, got[k].Whole)
		if b := r.block(r.z, 5, 0)[0]; b != 1 {
			t.Errorf("mapped %v: the disk reports %x whole, and its block 5 holds %d, not 1", mapped, got[k].Whole, b)
		}
	}
}

// The disk refills chunk z at 1.9 from an image with no block 115, then takes write 2.1 of that block, which a checkpoint maps while another
// chunk's undecided write has the replay start before the refill. 2.1's record rots. The refill's holes take the block back, so the disk holds
// 1.9 whole, as it reports.
func TestARefillReplayedOverALostLaterWriteTakesItsBlocksBack(t *testing.T) {
	t.Parallel()
	r := newRelogRun(t, ChunkVersion{Chunk: chunk(3), Version: MakeVersion(1, 9)})
	for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
		r.inv.Off(i)
	}
	r.replayFrom()
	r.s.Cover(testPool, r.z, 2)
	r.refill(map[uint16]byte{0: 9})
	r.commitAll()
	r.put(115, 1, 1)
	lba := r.items(r.s.Newest(testPool, r.z))[0].lba
	r.commitAll()
	r.checkpoint()
	disklogtest.RotHeader(r.disk, lba, 60, 1)
	restart(r.harness)
	if r.s.Err() != nil || r.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", r.s.Err(), r.s.LostLSN())
	}
	got, _ := r.peerState(0, 1)
	k := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == r.z })
	if k < 0 || got[k].Whole != MakeVersion(1, 9) || got[k].Doubt != 0 {
		t.Fatalf("the disk reports %+v, want 1.9 whole", got)
	}
	if e, ok := r.s.Index().Lookup(testPool, r.z, 115); ok && e.LBA != 0 {
		t.Errorf("block 115, a hole in 1.9, maps %+v", e)
	}
}
