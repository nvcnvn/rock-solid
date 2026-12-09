package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// gatedSlotWorkload is a primary's own whole-chunk writes, gated: one committed, one dropped by the
// next decision after its slot write is durable, whose freed slot a later gated write may take,
// and one left undecided.
func gatedSlotWorkload(h *harness) {
	c, d := crashChunks[0], crashChunks[1]
	h.persist(0, 1, 2, nil)
	h.settle()
	h.gated(c, 0, fill(core.ChunkSize, 0xc1), 2)
	h.gated(d, 0, fill(core.ChunkSize, 0xd1), 2)
	h.step()
	h.settle()
	kept := h.s.Newest(testPool, c)
	h.commit(c, kept)
	h.gated(c, 0, fill(core.ChunkSize, 0xc2), 2)
	h.settle()
	h.persist(0, 1, 3, []ChunkVersion{{Chunk: c, Version: kept}})
	h.settle()
	h.settleChunk(c, kept)
	h.settleChunk(d, h.s.Newest(testPool, d))
	h.gated(d, 0, fill(core.ChunkSize, 0xd2), 3)
	h.step()
	h.gated(c, 0, fill(core.ChunkSize, 0xc3), 3)
	h.settle()
	h.commit(d, h.s.Newest(testPool, d))
	h.settle()
}

// A primary's gated whole-chunk writes in chunk slots, committed, dropped and undecided, crashed at
// every action with none, half, all and all but the slot blocks landing: every recovery matches the
// crash oracle and keeps its slots in use exactly while a map refers to them or a held write pins them.
func TestCrashAtEveryActionWithGatedSlotWrites(t *testing.T) {
	t.Parallel()
	for _, depth := range []int{1, 2, 4} {
		t.Run(fmt.Sprint("depth ", depth), func(t *testing.T) {
			t.Parallel()
			cfg := crashConfig()
			cfg.Log.CommitDepth = depth
			geo := slotGeometry
			crashEveryAction(t, cfg, &geo, gatedSlotWorkload, false)
		})
	}
}

// A gated whole chunk durable in its slot is read neither live nor at its version before its
// commit; dropped by the decision, its slot comes free, and a later whole chunk reads as its own,
// before and after a restart.
func TestAGatedSlotWriteIsReadOnlyOnceCommittedAndADroppedOnesSlotIsReused(t *testing.T) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	c, d := chunk(2), chunk(3)
	old, dropped, other := pattern(1, core.ChunkSize), pattern(2, core.ChunkSize), pattern(3, core.ChunkSize)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(c, 0, old, 2)
	h.settle()
	v1 := h.s.Newest(testPool, c)
	h.commit(c, v1)
	h.settle()
	h.gated(c, 0, dropped, 2)
	h.settle()
	v2 := h.s.Newest(testPool, c)
	if got := h.slotsInUse(); len(got) != 2 {
		t.Fatalf("slots in use %v, want v1's and v2's", got)
	}
	if got := h.readNow(c, 0, core.ChunkSize); !bytes.Equal(got, old) {
		t.Fatalf("an uncommitted gated slot write reads: byte %d differs", firstDiff(got, old))
	}
	id := h.readAt(c, 0, core.BlockSize, v2)
	h.settle()
	if r := h.reply(id); !errors.Is(r.Err, ErrNoVersion) {
		t.Fatalf("a read at the uncommitted version: %+v", r)
	}
	h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: c, Version: v1}}))
	h.settleChunk(c, v1)
	h.holds()
	h.checkSlots()
	if got := h.slotsInUse(); len(got) != 1 {
		t.Fatalf("slots in use %v after the drop, want v1's alone", got)
	}
	h.gated(d, 0, other, 3)
	h.settle()
	h.commit(d, h.s.Newest(testPool, d))
	h.settle()
	h.holds()
	for _, restarted := range []bool{false, true} {
		if ch, _ := h.s.Index().Chunk(testPool, c); ch.Version != v1 {
			t.Fatalf("restarted %v: c is at %#x, not the kept %#x", restarted, ch.Version, v1)
		}
		if got := h.readNow(d, 0, core.ChunkSize); !bytes.Equal(got, other) {
			t.Fatalf("restarted %v: d reads byte %d of another version", restarted, firstDiff(got, other))
		}
		if restarted {
			break
		}
		restart(h)
		h.sync(h.persist(0, 1, 4, nil))
		for _, ch := range chunksOf(h.s.Unsettled(nil)) {
			h.settleChunk(ch, h.s.Newest(testPool, ch))
		}
		h.holds()
		h.checkSlots()
		if !slices.Equal(chunksOf(h.s.Unsettled(nil)), nil) {
			t.Fatalf("unsettled after the decision: %v", h.s.Unsettled(nil))
		}
	}
}

// Across the restart of a primary holding a committed, undecided gated write, the replay invariant
// leaves out the held chunk with the counts its extents name, a chunk slot's as a record's.
func TestTheReplayCheckLeavesOutAHeldGatedSlotWrite(t *testing.T) {
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprint("whole ", whole), func(t *testing.T) {
			h := newHarnessOn(t, testConfig(), slotGeometry)
			h.inv.Off(invReads)
			n := core.ChunkSize
			if !whole {
				n = 8 * core.BlockSize
			}
			h.sync(h.persist(0, 1, 2, nil))
			h.gated(chunkC, 0, pattern(1, n), 2)
			h.settle()
			h.commit(chunkC, h.s.Newest(testPool, chunkC))
			h.settle()
			restart(h)
			h.holds()
			h.checkSlots()
		})
	}
}
