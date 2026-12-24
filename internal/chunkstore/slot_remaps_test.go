package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// A primary holds 2.1, a whole chunk in a slot, over 1.1. Its decision of interval 3 keeps 2.1, but interval 3 never activates, so 2.1 stays held; the
// decision of interval 4, made without this disk's copy, lists the chunk for 1.1 and drops it. A restart reads decision 3 first and maps 2.1 in its slot. An
// operator then gives the interval up: the disk's copy is 2.1 again and must read.
func TestASlotWaitsAfterOneDecisionKeptItsWriteAndTheNextDroppedIt(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	for _, i := range []string{invReplay, invAcked, invReads, invVersions} {
		h.inv.Off(i)
	}
	a := chunk(2)
	h.sync(h.memberWrite(a, 0, 4, MakeVersion(1, 1), 0x11))
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	slot := h.slotsInUse()[0]
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: a, Version: MakeVersion(1, 1)}}))
	h.settle()
	h.takeSlot(slot, 4)
	restart(h)
	h.checkSlots()
	h.giveUp(a, 5)
	id := h.read(a, 0, core.BlockSize)
	h.settle()
	if r := h.reply(id); r.Err != nil {
		t.Fatalf("the chunk does not read after the give-up: %v", r.Err)
	} else if got := h.ctx.Pool.Bytes(r.Buf)[0]; got != 0xaa {
		t.Fatalf("the chunk reads %x after the give-up, want aa", got)
	}
}

// Chunk a holds 2.1 in records and 2.2 whole in a slot; a write of the other PG, still undecided, lies between them. Decision 3 keeps both and names neither.
// One of 2.1's records rots: the first start finds 2.2 over a write in part and drops it. A checkpoint later, the second start reads the log from past 2.1,
// finds 2.2 alone, whole, and maps it: its slot must still hold it.
func TestASlotWaitsAfterAStartDroppedItsWriteForAnotherOnesLoss(t *testing.T) {
	t.Parallel()
	for _, reuse := range []bool{false, true} {
		h := newHarnessOn(t, testConfig(), slotSeedGeometry)
		for _, i := range []string{invReplay, invAcked, invReads, invVersions, invUsage, invPools, invRebuild, invMove, invPunched, invSlots} {
			h.inv.Off(i)
		}
		a := chunk(2)
		pg := core.PGIndexOf(a.Hash(), 2)
		h.sync(h.memberWrite(a, 0, 4, MakeVersion(1, 1), 0x11))
		h.sync(h.persist(0, 2, 2, nil))
		h.sync(h.persist(1, 2, 2, nil))
		h.gated(a, 0, fill(600*core.BlockSize, 0xbb), 2)
		h.settle()
		o := &h.s.ops[h.s.chunks[h.s.chunkOf[PoolChunk{testPool, a}]].pending[0]]
		torn := o.items[len(o.items)-1].lba
		h.gated(otherPG(a), 0, fill(core.BlockSize, 0x77), 2)
		h.settle()
		h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
		h.settle()
		slot := h.slotsInUse()[0]
		h.sync(h.persist(pg, 2, 3, nil))
		h.settleChunk(a, MakeVersion(2, 2))
		h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
		disklogtest.RotHeader(h.disk, torn, 60, 1)
		restart(h)
		if err := h.s.CheckSlots(); err != nil {
			t.Fatalf("reuse %v: after the first start: %v", reuse, err)
		}
		if reuse {
			h.takeSlot(slot, 4)
		}
		h.checkpointed()
		restart(h)
		if err := h.s.CheckSlots(); err != nil {
			t.Errorf("reuse %v: after the second start: %v", reuse, err)
		}
		if e, _ := h.s.Index().Lookup(testPool, a, 0); e.BlockLBA(0) == slot && h.disk.Read(slot, 1)[0] != 0xaa {
			t.Errorf("reuse %v: the index maps 2.2 in slot %d, whose block 0 holds %x", reuse, slot, h.disk.Read(slot, 1)[0])
		}
	}
}
