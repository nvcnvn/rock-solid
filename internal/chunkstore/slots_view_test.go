package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A slot an overwrite emptied, waiting for the replay floor, stays in use in the log and counts
// among the slots releasing too, as explain disk words them: one chunk overwritten whole once
// leaves two slots in use, one of them releasing.
func TestSlotsInUseCountTheEmptiedSlotsWaiting(t *testing.T) {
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
	if c.SlotsInUse != 2 {
		t.Fatalf("%d slots in use, want the chunk's and the one releasing", c.SlotsInUse)
	}
}
