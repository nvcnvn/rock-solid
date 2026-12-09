package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// supplyGood hands the store another member's copy of f's block, good.
func (h *harness) supplyGood(f BaseFetch, good []byte) {
	h.t.Helper()
	buf, err := h.pool.Alloc(core.BlockSize)
	if err != nil {
		h.t.Fatal(err)
	}
	copy(h.pool.Bytes(buf), good)
	h.s.SupplyBase(&h.ctx, f, buf, nil, &h.out)
	h.take()
	h.settle()
}

func (h *harness) indexHolds() {
	h.t.Helper()
	if err := h.s.Index().Check(); err != nil {
		h.t.Fatal(err)
	}
	h.checkSlots()
}

// slotBlockFive writes chunkC whole into its slot, then everything but block 5 into the log, and
// freezes the chunk at epoch 1 with a write of block over; it returns the slot and the data.
func slotBlockFive(t *testing.T, over uint16) (*harness, core.LBA, []byte) {
	h := newHarnessOn(t, testConfig(), slotGeometry)
	data := pattern(7, core.ChunkSize)
	h.sync(h.write(chunkC, 0, data, 0))
	slot := slotGeometry.SlotLBA(1, 0)
	h.sync(h.write(chunkC, 0, fill(5*core.BlockSize, 0x11), 0))
	h.sync(h.write(chunkC, 6*core.BlockSize, fill((core.BlocksPerChunk-6)*core.BlockSize, 0x22), 0))
	h.sync(h.write(chunkC, uint32(over)*core.BlockSize, fill(core.BlockSize, 0x33), 1))
	return h, slot, data
}

// A repair of a slot block the live and a frozen map both hold moves it out of both: the slot
// counts both and goes back, and both read the block's bytes, before and after a crash.
func TestARepairOfASlotBlockTwoMapsHoldMovesBoth(t *testing.T) {
	h, slot, data := slotBlockFive(t, 0)
	ix := h.s.Index()
	e, _ := ix.Lookup(testPool, chunkC, 5)
	if ix.Live(slot) != 2 {
		t.Fatalf("slot count %d, want 2", ix.Live(slot))
	}
	want := data[5*core.BlockSize:][:core.BlockSize]
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: chunkC, Block: 5, Version: e.Version, LBA: e.BlockLBA(5)}, want)
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is still in use", slot)
	}
	for _, ep := range []uint64{0, 1} {
		if got := h.block(chunkC, 5, ep); !bytes.Equal(got, want) {
			t.Fatalf("epoch %d reads % x...", ep, got[:8])
		}
	}
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.recoverStore(disklog.ModeOpen)
	h.indexHolds()
	for _, ep := range []uint64{0, 1} {
		if got := h.block(chunkC, 5, ep); !bytes.Equal(got, want) {
			t.Fatalf("after the restart epoch %d reads % x...", ep, got[:8])
		}
	}
}

// A read in flight on the last block of a chunk slot keeps the slot from going back when a repair
// moves the block out; it reads the slot's bytes, and the slot goes back once it ends.
func TestARepairEmptyingASlotWaitsForAReadInFlight(t *testing.T) {
	h, slot, data := slotBlockFive(t, 0)
	ix := h.s.Index()
	e, _ := ix.Lookup(testPool, chunkC, 5)
	want := data[5*core.BlockSize:][:core.BlockSize]
	id := h.read(chunkC, 5*core.BlockSize, core.BlockSize)
	parked := h.queue
	h.queue = nil
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: chunkC, Block: 5, Version: e.Version, LBA: e.BlockLBA(5)}, want)
	if n, _ := ix.Lookup(testPool, chunkC, 5); n.BlockLBA(5) == e.BlockLBA(5) {
		t.Fatal("the repair moved nothing")
	}
	if !slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d went back under a read in flight; parked %+v", slot, parked)
	}
	h.queue = append(h.queue, parked...)
	h.settle()
	if got := h.bytesOf(id, 5*core.BlockSize, core.BlockSize); !bytes.Equal(got, want) {
		t.Fatalf("the read in flight read % x...", got[:8])
	}
	h.indexHolds()
	if slices.Contains(h.slotsInUse(), slot) {
		t.Fatalf("slot %d is still in use once the read ended", slot)
	}
}
