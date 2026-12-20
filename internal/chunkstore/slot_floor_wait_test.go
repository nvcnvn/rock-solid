package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// TestRecoveryFreesARepairedSlotBelowTheFloor checks replay frees a repaired slot whose held write a newer manifest maps.
func TestRecoveryFreesARepairedSlotBelowTheFloor(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	cfg.Log.MaxReplayBytes = 96 * core.BlockSize
	h := newHarnessOn(t, cfg, slotSeedGeometry)
	a, c := chunk(2), chunk(4)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	wLSN := h.s.Log().DurableLSN()
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	slot, inSlot := h.s.Index().slotOf(e)
	if !inSlot {
		t.Fatal("no slot")
	}
	h.sync(h.memberWrite(a, 1, core.BlocksPerChunk-1, MakeVersion(2, 2), 0xcc))
	i := uint32(1)
	for ; h.s.Log().NewestReplay() <= wLSN; i++ {
		if i == 2000 {
			t.Fatalf("no manifest past the write: newest replay %d, floor %d, write %d", h.s.Log().NewestReplay(), h.s.Log().ReplayFloor(), wLSN)
		}
		h.sync(h.memberWrite(c, uint16(i%8), 1, MakeVersion(2, i), byte(i)))
	}
	t.Logf("write LSN %d, newest replay %d, floor %d", wLSN, h.s.Log().NewestReplay(), h.s.Log().ReplayFloor())
	if h.s.Log().ReplayFloor() > wLSN {
		t.Skip("the floor passed the write too")
	}
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: 0, Version: e.Version, LBA: e.BlockLBA(0)}, fill(core.BlockSize, 0xaa))
	copyLSN := h.s.Log().DurableLSN()
	if !slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d back before the restart", slot)
	}
	h.inv.Off(invReplay)
	restart(h)
	floor := h.s.Log().ReplayFloor()
	t.Logf("after restart: floor %d, copy %d, newest replay %d", floor, copyLSN, h.s.Log().NewestReplay())
	if floor <= wLSN && !slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is back in the log after a restart while the replay floor %d lies before the held write at %d (copy at %d): a recovery that loads that manifest maps the write into it again", slot, floor, wLSN, copyLSN)
	}
}

// TestARepairedSlotOfAHeldWriteHoldsAcrossRestarts checks the slot stays kept or mapped across three restarts and a rewrite.
func TestARepairedSlotOfAHeldWriteHoldsAcrossRestarts(t *testing.T) {
	for _, rewrite := range []bool{false, true} {
		h := newHarnessOn(t, testConfig(), slotSeedGeometry)
		h.inv.Off(invReplay)
		a, c := chunk(2), chunk(4)
		h.sync(h.persist(0, 1, 2, nil))
		h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
		e, _ := h.s.Index().Lookup(testPool, a, 0)
		h.sync(h.memberWrite(a, 1, core.BlocksPerChunk-1, MakeVersion(2, 2), 0xcc))
		h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: 0, Version: e.Version, LBA: e.BlockLBA(0)}, fill(core.BlockSize, 0xaa))
		for i := uint32(1); i <= 64; i++ {
			h.sync(h.memberWrite(c, 0, 64, MakeVersion(2, i), byte(i)))
		}
		restart(h)
		h.checkSlots()
		for i := range 64 {
			h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
		}
		restart(h)
		h.checkSlots()
		h.sync(h.persist(0, 1, 3, nil))
		h.settleChunk(a, MakeVersion(2, 2))
		h.checkSlots()
		if rewrite {
			h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(3, 1), 0xdd))
			h.sync(h.persist(0, 1, 4, nil))
		}
		for i := range 64 {
			h.sync(h.write(chunk(1), 0, fill(64*core.BlockSize, byte(i)), 0))
		}
		restart(h)
		h.checkSlots()
		want := byte(0xaa)
		if rewrite {
			want = 0xdd
		}
		if got := h.block(a, 0, 0); got[0] != want || got[core.BlockSize-1] != want {
			t.Fatalf("rewrite %v: block 0 reads % x...", rewrite, got[:8])
		}
		h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(5, 1), 0xee))
		h.checkSlots()
	}
}

// TestARepairedSlotWaitingOnTheFloorIsShownAndFreedWithoutADecision checks the slot shows as waiting and comes back once the floor passes.
func TestARepairedSlotWaitingOnTheFloorIsShownAndFreedWithoutADecision(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxRecordBytes = 16 * core.BlockSize
	cfg.Log.MaxReplayBytes = 96 * core.BlockSize
	h := newHarnessOn(t, cfg, slotSeedGeometry)
	a := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	slot, _ := h.s.Index().slotOf(e)
	h.sync(h.memberWrite(a, 1, core.BlocksPerChunk-1, MakeVersion(2, 2), 0xcc))
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: 0, Version: e.Version, LBA: e.BlockLBA(0)}, fill(core.BlockSize, 0xaa))
	copyLSN := h.s.Log().DurableLSN()
	if f := h.s.ReplayFloor(); f.Slots != 1 || !slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("floor %+v, slots in use %v: want slot %d waiting and shown", f, h.slotsInUse(), slot)
	}
	for i := 0; h.s.Log().ReplayFloor() <= copyLSN; i++ {
		if i == 500 {
			t.Fatalf("floor %d never passed the copy at %d", h.s.Log().ReplayFloor(), copyLSN)
		}
		h.sync(h.write(chunk(1), uint32(i%8)*core.BlockSize, fill(core.BlockSize, byte(i)), 0))
	}
	h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
	if f := h.s.ReplayFloor(); f.Slots != 0 || slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("floor %d past the copy %d: %+v, slot %d still in use %v", h.s.Log().ReplayFloor(), copyLSN, f, slot, h.slotsInUse())
	}
	h.checkSlots()
}
