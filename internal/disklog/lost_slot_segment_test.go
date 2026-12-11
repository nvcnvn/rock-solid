package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lostInASlotSegment is a slot harness restarted with a lost record in slot segment 2, whose
// last slot the store has freed again since.
func lostInASlotSegment(t *testing.T) (*harness, disklog.Event) {
	h, lost := lostInASlotSegmentInUse(t)
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	return h, lost
}

// lostInASlotSegmentInUse is lostInASlotSegment before the store frees the replayed slot.
func lostInASlotSegmentInUse(t *testing.T) (*harness, disklog.Event) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	n := len(h.eventsOf(disklog.Durable))
	h.submit(disklog.Cold, h.write(4, 1, 4))
	h.run()
	lost := h.eventsOf(disklog.Durable)[n]
	for i := uint32(5); i < 9; i++ {
		h.submit(disklog.Hot, h.write(i, 1, uint64(i)))
		h.run()
	}
	h.disk.StickyBad(lost.LBA, lost.LBA, sim.DamageRead)
	h.crashLanding()
	if res := h.reopen(); res.lost != lost.LSN {
		t.Fatalf("first restart: lost %d", res.lost)
	}
	return h, lost
}

// A slot segment freed with its last slot and opened again by a cold round whose record becomes
// durable and then loses its header: recovery, reading no record there, takes the segment for a
// slot segment. Once the store frees the slot, the segment stays used and empty until a checkpoint
// since the restart; freed and reused before then, the next restart finds no hole for the lost LSN.
func TestALostRecordInASlotSegmentOpenedAgainKeepsItsHole(t *testing.T) {
	h, lost := lostInASlotSegment(t)
	for i := uint32(0); i < 3000; i++ {
		k := h.submit(disklog.Cold, h.write(20+i%50, 1, uint64(100+i)))
		h.run()
		if h.durableOf(k).Segment == 2 {
			t.Fatalf("segment 2 reused at write %d, before a checkpoint since the restart", i)
		}
	}
	if u, _ := h.log.Usage(2); u != (disklog.SegmentUsage{Segment: 2, State: disklog.SegmentUsed}) || h.log.Cleanable(2) {
		t.Fatalf("segment 2, held: %+v, cleanable %v; want used, empty, not cleanable", u, h.log.Cleanable(2))
	}
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != lost.LSN {
		t.Fatalf("second restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
}

// A held slot segment freed with its last slot is used and empty in the manifests taken while the
// hold lasts, and cleanable once a checkpoint since the restart is named.
func TestAHeldSlotSegmentIsFreedAfterACheckpoint(t *testing.T) {
	h, _ := lostInASlotSegment(t)
	b := h.checkpointRuns(nil, 1)
	h.checkpointRuns(b.runs, 0)
	h.nameManifest()
	if !h.log.Cleanable(2) {
		t.Fatalf("segment 2 not cleanable past a named checkpoint since the restart")
	}
	h.crashLanding()
	h.reopen()
	if u, _ := h.log.Usage(2); u.State != disklog.SegmentUsed {
		t.Fatalf("segment 2 after a restart: %+v, want used as the manifest lists it", u)
	}
}

// A hold that ends while the freed slot still waits for its release leaves the used, empty
// segment to the cleaner only after the release: freed before, it would get the release's TRIM
// under a lane that opened it since.
func TestAHeldSlotSegmentIsNotCleanableWhileItsSlotIsTaken(t *testing.T) {
	h, _ := lostInASlotSegmentInUse(t)
	h.submit(disklog.Hot, h.write(19, 1, 19))
	h.run()
	h.checkpointRuns(nil, 1)
	for i := uint32(0); !slices.ContainsFunc(h.pending, func(p pendingIO) bool {
		return p.act.Kind == core.ActDiskWrite && uint64(p.act.LBA)%uint64(h.geo.SegmentBlocks) == 0
	}); i++ {
		if i == 3000 {
			t.Fatal("no round opened a segment")
		}
		h.run()
		h.submit(disklog.Hot, h.write(20+i%50, 40, uint64(100+i)))
	}
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	if h.log.Held(2) {
		t.Fatal("segment 2 still held: no test of a hold ending before the release")
	}
	if u, _ := h.log.Usage(2); u.State != disklog.SegmentUsed || h.log.Cleanable(2) {
		t.Fatalf("segment 2 before its slot's release: %+v, cleanable %v", u, h.log.Cleanable(2))
	}
	h.submit(disklog.Hot, h.write(19, 1, 20))
	h.run()
	if !h.log.Cleanable(2) {
		t.Fatal("segment 2 not cleanable after its slot's release")
	}
}

// A held slot segment takes no new slot either. With slot 0 freed before a checkpoint and slot 1
// after it, the restart replays only slot 1 into the segment, whose slot 0 holds the hole: a slot
// write to it would overwrite the hole, so it goes to another slot segment as full.
func TestAHeldSlotSegmentTakesNoNewSlot(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.submit(disklog.Hot, h.whole(3, 1, chunkData(3, 1)))
	h.run()
	h.wantSlots(h.geo.SlotLBA(2, 0), h.geo.SlotLBA(2, 1))
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(4, 1, 4))
	h.run()
	h.checkpointRuns(nil, 1)
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 1), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(5, 1, 5))
	h.run()
	k := h.submit(disklog.Cold, h.write(6, 1, 6))
	h.run()
	lost := h.durableOf(k)
	if lost.Segment != 2 {
		t.Fatalf("cold record in segment %d", lost.Segment)
	}
	k = h.submit(disklog.Hot, h.whole(11, 1, chunkData(11, 1)))
	h.run()
	other := h.durableOf(k).Entries[0].Segment
	for i := uint32(7); i < 11; i++ {
		h.submit(disklog.Hot, h.write(i, 1, uint64(i)))
		h.run()
	}
	h.disk.StickyBad(lost.LBA, lost.LBA, sim.DamageRead)
	h.crashLanding()
	if res := h.reopen(); res.lost != lost.LSN {
		t.Fatalf("first restart: lost %d", res.lost)
	}
	h.wantSlots(h.geo.SlotLBA(2, 1), h.geo.SlotLBA(other, 0))
	k = h.submit(disklog.Hot, h.whole(12, 2, chunkData(12, 2)))
	h.run()
	if e := h.durableOf(k).Entries[0]; e.Segment != other {
		t.Fatalf("a slot write took slot %d of segment %d, not the free slot of segment %d past held segment 2", e.Slot, e.Segment, other)
	}
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != lost.LSN {
		t.Fatalf("second restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
}
