package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A disk with segments of every kind: full and open ones of three lanes, one freed since the manifest, one that held a slot, and never used
// ones. It returns the one that held a slot and the LSN of the newest record, which is acknowledged.
func everySegmentKind(t *testing.T) (h *harness, slot uint32, acked uint64) {
	h = slotHarness(t, 4096, 12, testConfig(1024))
	h.put(disklog.Hot, h.whole(500, 2, chunkData(2, 2)))
	for i := uint32(1); i <= 6; i++ {
		h.put(disklog.Cold, h.write(i, 1010, uint64(i)))
	}
	h.mergePiece(1, runOwner, 5000, 9)
	h.run()
	seg := uint32(placesOf(h)[2] / core.LBA(h.geo.SegmentBlocks))
	checkpointAt(t, h, h.log.DurableLSN())
	u, _ := h.log.Usage(seg)
	h.log.AddLive(seg, -int(u.Live))
	if err := h.log.Free(&h.ctx, seg, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	for u := (disklog.SegmentUsage{}); u.State != disklog.SegmentSlot; {
		slot++
		u, _ = h.log.Usage(slot)
	}
	if err := h.log.FreeSlot(h.geo.SlotLBA(slot, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.put(disklog.Hot, h.write(600, 5, 600))
	return h, slot, h.log.DurableLSN()
}

// A read that fails once, of any block a start reads to learn what the segments are, costs nothing: the start opens with every record and
// leaves nothing for its caller to prove. A bad second block of a segment that holds nothing may be the first record of one opened again whose
// header the drive dropped, so there the start refuses, and names it.
func TestAFailedReadOfASegmentsHeadIsReadAgain(t *testing.T) {
	h, slot, acked := everySegmentKind(t)
	h.crashLanding()
	im := h.image(nil)
	for s := uint32(1); s < h.geo.SegmentCount; s++ {
		for b := range core.LBA(3) {
			h.load(im)
			failed := h.failTimes(h.geo.LBA(s, 0)+b, 1)
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || res.durable != acked || len(res.lostRecords)+len(res.doubted)+len(res.slotHeads) != 0 {
				t.Errorf("segment %d block %d fails %d reads: %v, slot heads %v; want LSN %d", s, b, *failed, res, res.slotHeads, acked)
			}
		}
	}
	h.load(im)
	last := h.geo.SegmentCount - 1
	h.failTimes(h.geo.LBA(last, 1), -1)
	wantUnread(t, h, h.geo.LBA(last, 1))
	h.load(im)
	h.failTimes(h.geo.LBA(slot, 1), -1)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(res.slotHeads, []uint32{slot}) {
		t.Errorf("block 1 of slot segment %d bad: %v, slot heads %v; want the caller asked", slot, res, res.slotHeads)
	}
}
