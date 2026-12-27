package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// olderBesideLost has a write the store's index holds lie between two others of its lane. After its checkpoint come chunk 4's write behind it, a
// whole chunk, whose record lies in another lane, another write, and a merge step's checkpoint, which keeps the index's replay LSN. For one
// start a link error fails the reads of two headers, the older write's and that of lost. The start loses lost, as it must; the older write reads well after.
func olderBesideLost(t *testing.T, lost core.ChunkID) {
	cfg := testConfig()
	cfg.HeaderCache = 0
	h := newHarnessOn(t, cfg, slotGeometry)
	older := chunk(2)
	h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 0x10), 0))
	h.sync(h.write(older, 0, fill(core.BlockSize, 0x11), 0))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	h.sync(h.write(chunk(4), 0, fill(core.BlockSize, 0x44), 0))
	h.sync(h.write(chunkC, 0, pattern(1, core.ChunkSize), 0))
	h.sync(h.write(chunk(5), 0, fill(core.BlockSize, 0x55), 0))
	h.s.beginCheckpoint(&h.ctx, false, &h.out)
	h.take()
	h.settle()
	for i := byte(0); i < 40; i++ {
		h.sync(h.write(chunk(3), 0, fill(120*core.BlockSize, 0x33+i), 0)) // until a segment opens, whose header names the manifest
	}
	a, _ := h.s.Index().Lookup(testPool, older, 0)
	w, _ := h.s.Index().Lookup(testPool, lost, 0)
	down := true
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		covers := func(l core.LBA) bool { return op.LBA <= l && l < op.LBA+core.LBA(op.Blocks) }
		return down && op.Kind == core.ActDiskRead && (covers(a.Header) || covers(w.Header))
	}})
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.crashIf = nil
	h.disk.Crash(func(int, core.LBA) bool { return false })
	h.recoverStore(disklog.ModeOpen)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want one lost", h.s.Err(), h.s.LostLSN())
	}
	down = false
	id := h.read(older, 0, core.BlockSize)
	h.settle()
	if rp := h.reply(id); rp.Err != nil || !bytes.Equal(h.ctx.Pool.Bytes(rp.Buf)[:core.BlockSize], fill(core.BlockSize, 0x11)) {
		t.Fatalf("a read of the older write, whose block and header the disk held whole: %v", rp.Err)
	}
}

func TestAWriteBetweenTwoOthersReadsAfterAStartThatCouldNotReadItsHeader(t *testing.T) {
	olderBesideLost(t, chunkC)
}

// Nothing on the disk tells the place of the older write from that of the write behind it, which is lost: the store's index does.
func TestAWriteInFrontOfALostOneReadsAfterAStartThatCouldNotReadEitherHeader(t *testing.T) {
	olderBesideLost(t, chunk(4))
}
