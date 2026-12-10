package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Review: explain disk words SlotsInUse as "chunk slots hold a chunk" beside SlotsReleasing,
// "emptied, not given back yet". A slot an overwrite emptied, waiting for the replay floor, holds
// no chunk: count what the facts give for one chunk overwritten whole once.
func TestReviewSlotsInUseCountTheEmptiedSlotsWaiting(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	z := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(z, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0x5a))
	h.sync(h.memberWrite(z, 0, core.BlocksPerChunk, MakeVersion(2, 2), 0x5b))
	h.settle()
	c := h.s.Log().Segments()
	if r := h.s.SlotsReleasing(); r != 1 {
		t.Fatalf("%d slots releasing, want the one the overwrite emptied", r)
	}
	if c.SlotsInUse-uint32(h.s.SlotsReleasing()) != 1 || c.SlotsInUse != 1 {
		t.Fatalf("explain disk would say %d chunk slots hold a chunk, %d emptied, not given back yet: one chunk holds a slot",
			c.SlotsInUse, h.s.SlotsReleasing())
	}
}
