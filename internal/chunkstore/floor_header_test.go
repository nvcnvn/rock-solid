package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The last two records of a segment, a write behind the checkpoint and one after it, sit side by side, and for one start a link error fails
// every read of both headers. That start loses the newer write, as it must. The older one is in the store's index: once the disk reads well its
// block reads with its checksum, which only that header holds.
func TestAWriteBehindTheCheckpointReadsAfterAStartThatCouldNotReadItsHeader(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HeaderCache = 0
	h := newHarness(t, cfg)
	older, newer := chunk(1), chunk(2)
	h.sync(h.write(older, 0, fill(core.BlockSize, 0x11), 0))
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	h.settle()
	floor := h.s.replayLSN
	h.sync(h.write(newer, 0, fill(core.BlockSize, 0x22), 0))
	for i := byte(0); h.s.Log().ReplayFloor() < floor; i++ {
		h.sync(h.write(chunk(3), 0, fill(core.BlockSize, 0x33+i), 0)) // until a segment opens, whose header names the manifest
	}
	a, _ := h.s.Index().Lookup(testPool, older, 0)
	b, _ := h.s.Index().Lookup(testPool, newer, 0)
	if b.Header != a.Header+2 {
		t.Fatalf("headers at %d and %d; want them side by side", a.Header, b.Header)
	}
	down := true
	h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		covers := func(l core.LBA) bool { return op.LBA <= l && l < op.LBA+core.LBA(op.Blocks) }
		return down && op.Kind == core.ActDiskRead && (covers(a.Header) || covers(b.Header))
	}})
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d; want the newer write lost", h.s.Err(), h.s.LostLSN())
	}
	down = false
	id := h.read(older, 0, core.BlockSize)
	h.settle()
	if rp := h.reply(id); rp.Err != nil || !bytes.Equal(h.ctx.Pool.Bytes(rp.Buf)[:core.BlockSize], fill(core.BlockSize, 0x11)) {
		t.Fatalf("a read of the older write, whose block and header the disk held whole: %v", rp.Err)
	}
}
