package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A healthy PG's writes since its last decision are all held at replay, so placing one must not look at the others: a
// restart's replay ran quadratic in them, on the core that also serves the node.
func TestReplayPlacesAHeldWriteWithoutLookingAtTheOthers(t *testing.T) {
	t.Parallel()
	const writes = 1000
	h := newHarnessOn(t, testConfig(), disklog.Geometry{SegmentBlocks: 64, SegmentCount: 256})
	h.sync(h.persist(0, 1, 2, nil))
	data := fill(core.BlockSize, 0x11)
	for i := range uint32(writes) {
		h.sync(h.writeReq(chunk(i%(writes/2)), 0, data, Request{Interval: 2}))
	}
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	restart(h)
	if held := h.s.Gated(testPool, 1)[0]; held != writes {
		t.Fatalf("replay held %d writes, want all %d", held, writes)
	}
	if steps := h.s.heldSteps; steps > 4*writes {
		t.Errorf("replay looked at held writes %d times to place %d", steps, writes)
	}
}
