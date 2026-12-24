package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// reopenSlotSegment sends the cold lane's first record, which opens segment 2, free with chunk
// data at its first block, and executes the round's write without its flush.
func (h *harness) reopenSlotSegment() {
	h.t.Helper()
	h.submit(disklog.Cold, h.write(7, 1, 7))
	if len(h.pending) != 2 || h.pending[0].act.LBA != h.geo.LBA(2, 0) {
		h.t.Fatalf("pending %+v, want the cold lane opening segment 2", h.pending)
	}
	h.step(0)
}

// Regression (issue #237): a power cut lands a slot write's chunk data in a free segment and not
// its record, so the next recovery frees the segment with chunk data at its first block. The power
// cut of a later round that opens the segment for records lands that round's record at block 1 and
// not its segment header. Nothing acknowledged is missing, so the log opens, again and again.
func TestARoundInFlightOverALostSlotWritesDataIsNotCorruption(t *testing.T) {
	h := openOverSlotData(t, chunkData(2, 1))
	h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2))
	for range 2 {
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 1 {
			t.Fatalf("recovered to LSN %d, %v; want LSN 1, the last acknowledged", res.durable, res.err)
		}
	}
	h.submit(disklog.Cold, h.write(8, 1, 8))
	h.run()
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 2 {
		t.Fatalf("recovered to LSN %d, %v; want LSN 2, acknowledged since", res.durable, res.err)
	}
}

// One power cut is enough when the slot segment was freed and a manifest lists it free: its TRIM
// completes, the next round opens it at once, and the cut takes back the TRIM's zeros, which no
// flush followed, with the segment header, while the round's record lands.
func TestARoundInFlightOverAnUnflushedSlotTRIMIsNotCorruption(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.holdTrims = true
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	h.holdTrims = false
	h.run()
	acked := h.log.DurableLSN()
	h.reopenSlotSegment()
	h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2))
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
		t.Fatalf("recovered to LSN %d, %v; want LSN %d, the last acknowledged", res.durable, res.err, acked)
	}
}

// A first block past recognition is damage where the manifest lists the segment: its header was
// durable when the manifest was taken, so the acknowledged record appended since is corruption.
func TestAListedSegmentWithNoHeaderLeftIsCorruption(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	h.submit(disklog.Cold, h.write(7, 1, 7))
	h.run()
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	h.submit(disklog.Cold, h.write(8, 1, 8))
	h.run()
	for _, at := range []int{0, 16, 100} {
		disklogtest.RotHeader(h.disk, h.geo.LBA(2, 0), at, 0x10)
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err == nil {
		t.Fatalf("the acknowledged record in the listed segment was dropped: recovered to LSN %d", res.durable)
	}
}
