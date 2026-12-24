package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// takeSlot has other chunks' whole writes at interval take chunk slots until one takes slot, or the disk gave none of them up.
func (h *harness) takeSlot(slot core.LBA, interval uint32) {
	for v := uint32(1); v < 40; v++ {
		h.sync(h.memberWrite(chunk(4), 0, core.BlocksPerChunk, MakeVersion(interval, v), 0xee))
		if n, _ := h.s.Index().Lookup(testPool, chunk(4), 0); n.BlockLBA(0) == slot {
			return
		}
	}
}

// Chunk a holds write 2.1 whole in a chunk slot, and 2.2 over all of it but the last block. Interval 3 drops 2.2 and lists a for 2.1.
// A repair moves the last block out of the slot. A replay maps 2.1 there again, as it drops 2.2: until the replay floor passes 2.2 no other
// chunk may take the slot, or the disk calls 2.1 whole over that chunk's data.
func TestARepairedSlotUnderADroppedWriteIsNotReused(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a, last := chunk(2), uint16(core.BlocksPerChunk-1)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	slot, in := h.s.Index().slotOf(e)
	if !in {
		t.Fatal("the whole chunk took no slot")
	}
	h.sync(h.memberWrite(a, 0, last, MakeVersion(2, 2), 0xcc))
	h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: a, Version: MakeVersion(2, 1)}}))
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: last, Version: e.Version, LBA: e.BlockLBA(last)}, fill(core.BlockSize, 0xaa))
	if n, _ := h.s.Index().Lookup(testPool, a, last); n.BlockLBA(last) == e.BlockLBA(last) {
		t.Fatal("the repair moved nothing")
	}
	h.takeSlot(slot, 3)
	h.inv.Off(invReplay)
	restart(h)
	if ch, _ := h.s.Index().Chunk(testPool, a); ch.Whole != MakeVersion(2, 1) {
		t.Fatalf("after the restart %+v, want 2.1 whole", ch)
	}
	if got := h.block(a, 0, 0)[0]; got != 0xaa {
		t.Errorf("the disk calls 2.1 whole, and its block 0 holds %x, not aa", got)
	}
	h.checkSlots()
}

// The same with no other write: the repair copies every block of 2.1 out while a replay would still hold 2.1. It reads the copies first,
// maps none of them, and then maps 2.1 in the slot.
func TestASlotARepairEmptiedOfAnUndecidedWriteIsNotReused(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	slot, _ := h.s.Index().slotOf(e)
	for b := range uint16(core.BlocksPerChunk) {
		h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: b, Version: e.Version, LBA: e.BlockLBA(b)}, fill(core.BlockSize, 0xaa))
	}
	if n := h.s.Index().Live(slot); n != 0 {
		t.Fatalf("the repair left %d blocks in the slot", n)
	}
	h.takeSlot(slot, 2)
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, MakeVersion(2, 1))
	if got := h.block(a, 0, 0)[0]; got != 0xaa {
		t.Errorf("block 0 of 2.1 holds %x, not aa", got)
	}
	h.checkSlots()
}

// A decision on the log drops 2.1, a whole write in a slot: no replay maps it, so its slot goes back at once.
func TestASlotOfAWriteADecisionDroppedGoesBackAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: a, Version: MakeVersion(1, 9)}}))
	h.settleChunk(a, MakeVersion(1, 9))
	h.settle()
	if slots := h.slotsInUse(); len(slots) != 0 {
		t.Errorf("slots %v still in use", slots)
	}
}

// The table names the disk in no interval of the PG any more, so it drops 2.1, a whole write in a slot it held back, in memory alone. A replay
// holds 2.1 again until the disk's next decision, which may keep it if the disk is a member again by then.
func TestASlotOfAWriteDroppedInMemoryIsNotReused(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	slots := h.slotsInUse()
	if len(slots) != 1 {
		t.Fatalf("slots %v in use, want 2.1's alone", slots)
	}
	if err := h.s.DropLeft(&h.ctx, testPool, a, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.settle()
	h.takeSlot(slots[0], 2)
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, MakeVersion(2, 1))
	if ch, _ := h.s.Index().Chunk(testPool, a); ch.Whole != MakeVersion(2, 1) {
		t.Fatalf("after the restart and the decision %+v, want 2.1 whole", ch)
	}
	if got := h.block(a, 0, 0)[0]; got != 0xaa {
		t.Errorf("the disk calls 2.1 whole, and its block 0 holds %x, not aa", got)
	}
	h.checkSlots()
}

// The slot of a write dropped in memory waits for the replay floor to pass the write's record, and then goes back to the log.
func TestASlotOfAWriteDroppedInMemoryGoesBackPastTheReplayFloor(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	at, _ := heldRecord(h.s)
	if err := h.s.DropLeft(&h.ctx, testPool, a, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.settle()
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	h.take()
	for i := 0; h.s.Log().ReplayFloor() < at; i++ {
		if n := len(h.slotsInUse()); i == 1000 || n != 1 {
			t.Fatalf("after %d writes %d slots are in use, with the replay floor %d short of 2.1 at LSN %d", i, n, h.s.Log().ReplayFloor(), at)
		}
		h.sync(h.write(chunk(1), 0, fill(core.BlockSize, byte(i)), 0))
		h.settle()
	}
	h.sync(h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
	h.wantSlots()
}

// The same with 2.1 logged again as the drop comes, its new record landing after it: the floor passing the first record is not enough.
func TestASlotOfAWriteDroppedWhileLoggedAgainIsNotReused(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 256 * core.BlockSize
	r := &relogRun{harness: newHarnessOn(t, cfg, slotSeedGeometry), z: chunk(2)}
	r.inv.Off(invReplay)
	r.sync(r.persist(0, 1, 2, nil))
	r.gated(r.z, 0, fill(core.ChunkSize, 0xaa), 2)
	r.settle()
	slot := r.slotsInUse()[0]
	for i := 0; !r.s.cl.relog.sent; i++ {
		if i == 20_000 {
			t.Fatal("2.1 was never logged again")
		}
		if !r.step() {
			r.other()
		}
	}
	if err := r.s.DropLeft(&r.ctx, testPool, r.z, &r.out); err != nil {
		t.Fatal(err)
	}
	r.take()
	r.s.beginCheckpoint(&r.ctx, true, &r.out)
	r.take()
	r.settle()
	r.s.Log().NameNewestIfRoom()
	for from := r.s.Log().NewestReplay(); r.s.Log().ReplayFloor() < from; {
		r.other()
		r.settle()
	}
	r.takeSlot(slot, 2)
	restart(r.harness)
	r.sync(r.persist(0, 1, 3, nil))
	r.settleChunk(r.z, MakeVersion(2, 1))
	if ch, _ := r.s.Index().Chunk(testPool, r.z); ch.Whole != MakeVersion(2, 1) {
		t.Fatalf("after the restart and the decision %+v, want 2.1 whole", ch)
	}
	if got := r.block(r.z, 0, 0)[0]; got != 0xaa {
		t.Errorf("the disk calls 2.1 whole, and its block 0 holds %x, not aa", got)
	}
	r.checkSlots()
}

// The table named the disk in no interval while it held back 2.1, a whole write in a slot, so it dropped 2.1 in memory. The group comes back to the
// disk, and an operator gives the chunk up, which the disk logs. A restart holds 2.1 again until it reads the give-up, which drops it for good: the
// disk opens, the slot goes to another chunk at once, and a second restart over the same records leaves it there.
func TestAStartPastAGiveUpDropsASlotWriteForGood(t *testing.T) {
	t.Parallel()
	for _, older := range []bool{false, true} {
		h := newHarnessOn(t, testConfig(), slotSeedGeometry)
		for _, i := range []string{invReplay, invAcked, invReads} {
			h.inv.Off(i)
		}
		a, want := chunk(2), uint64(0)
		if older {
			want = MakeVersion(1, 1)
			h.sync(h.memberWrite(a, 0, 4, want, 0x11))
		}
		h.sync(h.persist(0, 1, 2, nil))
		h.sync(h.memberWrite(chunk(3), 0, 1, MakeVersion(2, 1), 1))
		h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
		h.settle()
		slot := h.slotsInUse()[0]
		if err := h.s.DropLeft(&h.ctx, testPool, a, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		h.settle()
		h.giveUp(a, 3)
		for start := range 2 {
			restart(h)
			if !h.s.Serving() {
				t.Fatalf("older %v, start %d: the disk does not open: %v", older, start, h.s.Err())
			}
			if ch, _ := h.s.Index().Chunk(testPool, a); ch.Whole != want {
				t.Fatalf("older %v, start %d: %+v, want the chunk whole at %#x", older, start, ch, want)
			}
			h.checkSlots()
			if start == 0 {
				h.takeSlot(slot, 4)
			}
			if e, _ := h.s.Index().Lookup(testPool, chunk(4), 0); start == 0 && e.BlockLBA(0) != slot {
				t.Fatalf("older %v: the slot of 2.1 still waits", older)
			}
		}
		h.sync(h.persist(0, 1, 5, nil))
		h.settleChunk(chunk(4), h.s.Newest(testPool, chunk(4)))
		if e, _ := h.s.Index().Lookup(testPool, chunk(4), 0); e.BlockLBA(0) != slot || h.block(chunk(4), 0, 0)[0] != 0xee {
			t.Errorf("older %v: the chunk that took the slot is mapped at %d, not %d, or reads other bytes", older, e.BlockLBA(0), slot)
		}
		h.checkSlots()
	}
}

// The disk never left its group. Rot after a power cut tears 2.1, a write in records, and 2.2 is whole in a slot. An operator gives the chunk up
// before any decision, and the disk logs that it goes back to 1.1, its newest whole version. The start after that opens.
func TestAStartPastAGiveUpOverATornWriteDropsASlotWrite(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	for _, i := range []string{invReplay, invAcked, invReads, invVersions, invUsage, invPools, invRebuild} {
		h.inv.Off(i)
	}
	a := chunk(2)
	h.sync(h.memberWrite(a, 0, 4, MakeVersion(1, 1), 0x11))
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(a, 0, fill(600*core.BlockSize, 0xbb), 2)
	h.settle()
	o := &h.s.ops[h.s.chunks[h.s.chunkOf[PoolChunk{testPool, a}]].pending[0]]
	torn := o.items[len(o.items)-1].lba
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	disklogtest.RotHeader(h.disk, torn, 60, 1)
	restart(h)
	if got := h.s.newestWhole(testPool, a); !h.s.Serving() || got != MakeVersion(1, 1) {
		t.Fatalf("after the first start the chunk is whole at %#x, want 1.1: %v", got, h.s.Err())
	}
	h.giveUp(a, 3)
	restart(h)
	if ch, _ := h.s.Index().Chunk(testPool, a); !h.s.Serving() || ch.Whole != MakeVersion(1, 1) {
		t.Fatalf("after the give-up and a start %+v, want 1.1 whole: %v", ch, h.s.Err())
	}
	h.checkSlots()
}

// Two whole writes held back, a's and then b's, lie in slots of one segment, and another PG's undecided write lies between them in the log. Both are dropped in
// memory, b's first. The replay floor passes a's record and stops short of b's, which a restart holds again: b's slot must still wait.
func TestASlotSegmentWaitsForItsNewestDroppedWrite(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotGeometry)
	for _, i := range []string{invReplay, invAcked, invReads, invVersions} {
		h.inv.Off(i)
	}
	a, b := chunk(2), chunk(5)
	pg := core.PGIndexOf(a.Hash(), 2)
	for i := uint32(6); core.PGIndexOf(b.Hash(), 2) != pg; i++ {
		b = chunk(i)
	}
	h.sync(h.persist(0, 2, 2, nil))
	h.sync(h.persist(1, 2, 2, nil))
	h.gated(a, 0, fill(core.ChunkSize, 0xaa), 2)
	h.settle()
	h.gated(otherPG(a), 0, fill(core.BlockSize, 0x77), 2)
	h.settle()
	h.gated(b, 0, fill(core.ChunkSize, 0xbb), 2)
	h.settle()
	slots := h.slotsInUse()
	if len(slots) != 2 || uint32(slots[0])/slotGeometry.SegmentBlocks != uint32(slots[1])/slotGeometry.SegmentBlocks {
		t.Fatalf("slots %v, want two of one segment", slots)
	}
	for _, c := range []core.ChunkID{b, a} {
		if err := h.s.DropLeft(&h.ctx, testPool, c, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
		h.settle()
	}
	h.checkpointed()
	h.takeSlot(slots[1], 2)
	restart(h)
	h.sync(h.persist(pg, 2, 3, nil))
	h.settleChunk(b, MakeVersion(2, 1))
	if got := h.block(b, 0, 0)[0]; got != 0xbb {
		t.Errorf("the disk calls b whole at 2.1, and its block 0 holds %x, not bb", got)
	}
	h.checkSlots()
}

// giveUp has the disk log that chunk c goes back to its newest whole version, as an operator gave its group's intervals up to interval up.
func (h *harness) giveUp(c core.ChunkID, interval uint32) {
	h.t.Helper()
	id := h.id()
	h.changed = true
	h.s.Revert(&h.ctx, id, testPool, c, interval, &h.out)
	h.take()
	h.settle()
	if err := h.reply(id).Err; err != nil {
		h.t.Fatal(err)
	}
}
