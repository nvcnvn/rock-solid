package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// One start cannot read two headers at the end of the hot lane: that of the newest record the checkpoint lists there, past what the
// index holds, and that of the last of n rounds in flight at a power cut, version 2.5 of a block. It opens without both, the PG decides
// again, the whole chunk is written at version 3.20, and the PG decides once more. At the next start both headers read well. The block still
// reads version 3.20's bytes, and the disk tells peering that version.
func TestAWriteDroppedAtOneStartHidesNoLaterOne(t *testing.T) {
	for _, n := range []uint32{2, 5} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { droppedHidesNoLater(t, n) })
	}
}

func droppedHidesNoLater(t *testing.T, n uint32) {
	cfg := testConfig()
	cfg.Log.CommitDepth = 8
	h := newHarnessWithPool(t, cfg, slotSeedGeometry, sim.NewPool(96<<20, 0), sim.DefaultDiskSettings())
	for _, i := range []string{invReplay, invAcked, invReads, invVersions} {
		h.inv.Off(i)
	}
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.numbered(chunk(1), 0, 1, MakeVersion(2, 1), 1))
	checkpoint := func(due bool) {
		h.s.beginCheckpoint(&h.ctx, due, &h.out)
		for h.s.checkpointing {
			h.s.pump(&h.ctx, &h.out)
			h.take()
			h.settle()
		}
	}
	checkpoint(true)
	h.sync(h.numbered(chunk(3), 0, 1, MakeVersion(2, 3), 3))
	checkpoint(false)          // one of a merge's step, which lists the record and leaves the index before it
	for i := range uint32(3) { // whole chunks, whose records open a segment of another lane, which names the manifest
		h.sync(h.memberWrite(chunk(50+i), 0, core.BlocksPerChunk, MakeVersion(2, 1), 9))
	}
	for i := range n - 1 {
		h.numbered(chunk(10+i), 0, 1, MakeVersion(2, 4), 4)
	}
	h.numbered(chunk(5), 0, 1, MakeVersion(2, 5), 5)
	h.settle()
	newest, _ := h.s.Index().Lookup(testPool, chunk(3), 0)
	torn, _ := h.s.Index().Lookup(testPool, chunk(10), 0)
	dropped, _ := h.s.Index().Lookup(testPool, chunk(5), 0)
	h.disk.FlipBit(torn.LBA, 7, 1)
	bad := true
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		return bad && (covers(op, newest.Header) || covers(op, dropped.Header))
	}})
	h.disk.Crash(func(int, core.LBA) bool { return false })
	if !h.reopen(disklog.ModeOpen) || h.s.LostLSN() == 0 {
		t.Fatalf("start 1: %v, lost LSN %d; want it to open past a lost record", h.s.Err(), h.s.LostLSN())
	}
	if e, ok := h.s.Index().Lookup(testPool, chunk(5), 0); ok {
		t.Fatalf("start 1 holds %+v of the round it cannot read", e)
	}
	bad = false
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.memberWrite(chunk(5), 0, core.BlocksPerChunk, MakeVersion(3, 20), 20))
	h.sync(h.persist(0, 1, 4, nil)) // another member restarted: from here on a start maps version 3.20 as it replays it
	h.settle()
	for start := 2; start <= 3; start++ {
		h.disk.Crash(func(int, core.LBA) bool { return false })
		if !h.reopen(disklog.ModeOpen) {
			t.Fatalf("start %d: the disk that served is refused: %v", start, h.s.Err())
		}
		if b := h.block(chunk(5), 0, 0); b[0] != 20 {
			t.Errorf("start %d: block 0 reads %d; 20 was acknowledged", start, b[0])
		}
		got, _ := h.peerState(0, 1)
		for _, p := range got {
			if want := MakeVersion(3, 20); p.Chunk == chunk(5) && (p.Logged != want || p.Whole != want) {
				t.Errorf("start %d: the disk tells peering %+v of the chunk; want version %#x whole", start, p, want)
			}
		}
	}
}
