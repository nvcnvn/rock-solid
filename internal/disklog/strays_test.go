package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// block0 reads each segment's first block from h's disk.
func (h *harness) block0(s uint32) []byte { return h.read(h.geo.LBA(s, 0), 1) }

// A lane open in a segment the free bitmap marks free is a stray, as issue #76 left one; a log
// with its lanes in used segments has none.
func TestStraysNameALaneOpenInAFreeSegment(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	if lanes, segs := h.log.Strays(h.block0); len(lanes) != 0 || len(segs) != 0 {
		t.Fatalf("a sound log has lanes %v open in free segments and free segments %v under current headers", lanes, segs)
	}
	for _, u := range disklog.SegmentUsageOf(h.log) {
		if u.State == disklog.SegmentUsed {
			disklog.FreeSegment(h.log, u.Segment, true)
		}
	}
	if lanes, _ := h.log.Strays(h.block0); len(lanes) == 0 {
		t.Fatal("with every used segment freed, no lane is open in a free segment")
	}
}

// A slot segment recovery frees under its own segment header, its torn record erased, keeps a
// header of this log at NextSeq or more, which the next recovery would take as used: a stray
// (review of issue #76).
func TestStraysNameAFreeSegmentUnderAHeaderPastNextSeq(t *testing.T) {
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
	h.submit(disklog.Cold, h.write(4, 1, 4))
	h.step(0)
	h.crashLanding(h.geo.LBA(2, 0), h.geo.LBA(2, 1))
	h.reopen()
	if _, segs := h.log.Strays(h.block0); !slices.Equal(segs, []uint32{2}) {
		t.Fatalf("free segments under a header past NextSeq: %v, want [2]", segs)
	}
}
