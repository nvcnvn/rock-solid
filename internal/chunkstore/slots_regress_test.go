package chunkstore

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Regression (review of Chunk slots): at commit_depth 2 a whole chunk written then punched, both
// acknowledged, freed its slot once the punch was durable, before any header named the write
// durable; the slot's TRIM then made recovery take the write for a round in flight, reporting
// the log corrupt or, pipelined, dropping acknowledged records.
func TestASlotFreedAtDepth2KeepsItsWriteRecoverable(t *testing.T) {
	t.Parallel()
	for _, pipelined := range []bool{false, true} {
		cfg := testConfig()
		cfg.Log.CommitDepth = 2
		h := newHarnessOn(t, cfg, slotGeometry)
		c, d := crashChunks[0], crashChunks[1]
		h.sync(h.write(d, 0, fill(core.BlockSize, 0xa0), 0))
		w := h.write(c, 0, fill(core.ChunkSize, 0xb1), 0)
		if !pipelined {
			h.sync(w)
		}
		p := h.punch(c, 0, core.ChunkSize, 0)
		h.sync(w)
		h.ok(p)
		acked := h.s.Log().DurableLSN()
		h.disk.Crash(func(int, core.LBA) bool { return true })
		h.recoverStore(disklog.ModeOpen)
		if got := h.s.Log().DurableLSN(); got != acked+1 {
			t.Fatalf("pipelined %v: acknowledged through LSN %d, recovered to %d, the start's own record included", pipelined, acked, got)
		}
		h.checkSlots()
	}
}

// Regression (review of Chunk slots): a read in flight from a slot does not let the slot go: a
// rewrite of its chunk made durable meanwhile, and whole chunks written after it, leave the slot
// unwritten until the read completes, which then reads the old chunk, not a checksum error.
func TestAReadInFlightKeepsItsSlot(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotGeometry)
	old := pattern(11, core.ChunkSize)
	h.sync(h.write(chunkC, 0, old, 0))
	id := h.read(chunkC, 0, 4*core.BlockSize)
	reads := slices.Clone(h.queue)
	h.queue = nil
	h.sync(h.write(chunkC, 0, pattern(12, core.ChunkSize), 0))
	for i := range uint32(6) {
		h.sync(h.write(core.ChunkID{Volume: 9, Index: i}, 0, pattern(13, core.ChunkSize), 0))
	}
	h.queue = append(h.queue, reads...)
	h.settle()
	if got := h.bytesOf(id, 0, 4*core.BlockSize); !bytes.Equal(got, old[:4*core.BlockSize]) {
		t.Fatalf("byte %d differs from the old chunk", firstDiff(got, old))
	}
	h.sync(h.write(core.ChunkID{Volume: 9, Index: 9}, 0, pattern(14, core.ChunkSize), 0))
	h.sync(h.write(core.ChunkID{Volume: 9, Index: 10}, 0, pattern(14, core.ChunkSize), 0))
	if !slices.Contains(h.slotsInUse(), slotGeometry.SlotLBA(1, 0)) {
		t.Fatalf("the slot is not reused once the read completed: %v", h.slotsInUse())
	}
	h.checkSlots()
}

// Regression (#156, seed 1181 of TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost): blocks 0
// and 1 of a slot segment, chunk data of its first slot, both fail their reads across a restart.
// The store opens while its index maps a slot of the segment, its first or another: a segment
// opened again for records holds no slot in use. With every chunk there punched first, nothing
// tells the segment from one opened again for records, and the store fails to open naming block 1.
func TestBothHeadBlocksOfASlotSegmentFailing(t *testing.T) {
	t.Parallel()
	other := chunk(5)
	for _, tc := range []struct {
		name    string
		punched []core.ChunkID
		opens   bool
	}{
		{"first slot mapped", nil, true},
		{"second slot mapped", []core.ChunkID{chunkC}, true},
		{"none mapped", []core.ChunkID{chunkC, other}, false},
	} {
		h := newHarnessOn(t, testConfig(), slotGeometry)
		h.sync(h.write(chunkC, 0, pattern(1, core.ChunkSize), 0))
		h.sync(h.write(other, 0, pattern(2, core.ChunkSize), 0))
		h.wantSlots(slotGeometry.SlotLBA(1, 0), slotGeometry.SlotLBA(1, 1))
		for _, c := range tc.punched {
			h.sync(h.punch(c, 0, core.ChunkSize, 0))
		}
		h.sync(h.write(crashChunks[1], 0, fill(core.BlockSize, 0xa0), 0))
		h.disk.StickyBad(slotGeometry.LBA(1, 0), slotGeometry.LBA(1, 1), sim.FailIO)
		h.disk.Crash(func(int, core.LBA) bool { return false })
		serving := h.reopen(disklog.ModeOpen)
		var ue *disklog.UnreadError
		switch {
		case tc.opens && !serving:
			t.Fatalf("%s: %v", tc.name, h.s.Err())
		case !tc.opens && (serving || !errors.As(h.s.Err(), &ue) || ue.Rule != disklog.RuleHeadBlocks || ue.LBA != slotGeometry.LBA(1, 1)):
			t.Fatalf("%s: serving %v, %v", tc.name, serving, h.s.Err())
		}
	}
}

// Block 1 alone of a slot segment fails its reads, and a power cut tears the log's last record. Block 0 is a chunk's data, or a TRIM's zeros, so nothing
// on the disk tells whether the segment was opened again for records and lost its header. The store opens while its index maps a slot there. With none mapped
// it fails to open naming block 1, and leaves the torn record as it was.
func TestOneBadHeadBlockOfASlotSegmentBesideATornRecord(t *testing.T) {
	t.Parallel()
	for _, mapped := range []bool{true, false} {
		h := newHarnessOn(t, testConfig(), slotGeometry)
		h.inv.Off(invReplay) // the start doubts the torn record's chunk, as rot leaves the same bytes
		h.sync(h.write(chunkC, 0, pattern(1, core.ChunkSize), 0))
		h.wantSlots(slotGeometry.SlotLBA(1, 0))
		if !mapped {
			h.sync(h.punch(chunkC, 0, core.ChunkSize, 0))
		}
		h.sync(h.write(crashChunks[1], 0, fill(core.BlockSize, 0xa0), 0))
		e, _ := h.s.Index().Lookup(testPool, crashChunks[1], 0)
		torn, bad := e.LBA+1, slotGeometry.LBA(1, 1)
		h.write(crashChunks[1], 0, fill(8*core.BlockSize, 0xa1), 0)
		for h.disk.Read(torn+8, 1)[0] != 0xa1 {
			if !h.step() {
				t.Fatal("the last write does not follow the one before it")
			}
		}
		h.queue = nil
		h.disk.Crash(func(_ int, lba core.LBA) bool { return lba <= torn || lba > torn+4 })
		was := bytes.Clone(h.disk.Read(torn, 9))
		h.disk.FailReads(bad)
		serving := h.reopen(disklog.ModeOpen)
		kept := bytes.Equal(h.disk.Read(torn, 9), was)
		var ue *disklog.UnreadError
		switch {
		case mapped && (!serving || kept):
			t.Fatalf("a slot mapped: serving %v, torn record left %v, %v", serving, kept, h.s.Err())
		case !mapped && (serving || !kept || !errors.As(h.s.Err(), &ue) || ue.Rule != disklog.RuleHeadBlocks || ue.LBA != bad):
			t.Fatalf("no slot mapped: serving %v, torn record left %v, %v", serving, kept, h.s.Err())
		}
	}
}

// A member's whole-chunk write that replay holds for its PG's decision maps no slot yet, but names
// one: a segment opened again for records has none named, so the store opens with blocks 0 and 1
// of the slot's segment unreadable, still holding the write.
func TestBothHeadBlocksOfASlotSegmentAHeldWriteNames(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotGeometry)
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	z := chunk(2)
	h.sync(h.persist(0, 1, 2, nil))
	v := MakeVersion(2, 1)
	h.sync(h.memberWrite(z, 0, core.BlocksPerChunk, v, 0x5a))
	restart(h)
	held := oldestHeld(h.s)
	if held == nil || held.entry.Kind != disklog.EntrySlot {
		t.Fatalf("replay holds %+v, not the slot write", held)
	}
	seg := held.entry.Segment
	for i := range 4 {
		h.sync(h.write(chunk(1), 0, fill(4*core.BlockSize, byte(i)), 0))
	}
	h.disk.StickyBad(slotGeometry.LBA(seg, 0), slotGeometry.LBA(seg, 1), sim.FailIO)
	h.disk.Crash(func(int, core.LBA) bool { return false })
	if !h.reopen(disklog.ModeOpen) {
		t.Fatalf("a slot segment a held write names: %v", h.s.Err())
	}
	if again := oldestHeld(h.s); again == nil || again.entry != held.entry {
		t.Fatalf("replay holds %+v, not the slot write", again)
	}
}

// Regression (#189, seed 85933497436 of TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost): a repair moved the last
// block a chunk slot held out of it, and the slot went back, though replay holds the slot's write until a decision and
// applies the repair's copy, which it reads first, to nothing. Once the log opened the slot's segment again for
// records, a restart mapped the chunk into it, and the chunk's next write panicked on the log's refusal to free it.
func TestARepairEmptyingASlotOfAWriteReplayHoldsKeepsTheSlotAcrossARestart(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotSeedGeometry)
	a, c := chunk(2), chunk(4)
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	if _, inSlot := h.s.Index().slotOf(e); !inSlot {
		t.Fatalf("the whole chunk took no slot: %+v", e)
	}
	h.sync(h.memberWrite(a, 1, core.BlocksPerChunk-1, MakeVersion(2, 2), 0xcc))
	h.supplyGood(BaseFetch{Pool: testPool, Chunk: a, Block: 0, Version: e.Version, LBA: e.BlockLBA(0)}, fill(core.BlockSize, 0xaa))
	if n, _ := h.s.Index().Lookup(testPool, a, 0); n.BlockLBA(0) == e.BlockLBA(0) {
		t.Fatal("the repair moved nothing")
	}
	for i := uint32(1); i <= 64; i++ {
		h.sync(h.memberWrite(c, 0, 64, MakeVersion(2, i), byte(i)))
	}
	h.inv.Off(invReplay)
	restart(h)
	h.sync(h.persist(0, 1, 3, nil))
	h.settleChunk(a, MakeVersion(2, 2))
	h.checkSlots()
	if got := h.block(a, 0, 0); !bytes.Equal(got, fill(core.BlockSize, 0xaa)) {
		t.Fatalf("block 0 reads % x...", got[:8])
	}
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(3, 1), 0xdd))
	h.checkSlots()
}
