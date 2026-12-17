package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// openOverSlotData leaves chunk data at the first block of segment 2, free, as a power cut that lands a
// slot write and not its record does, and executes the write of the round that opens the segment next.
func openOverSlotData(t *testing.T) *harness {
	t.Helper()
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	for len(h.pending) > 1 {
		h.step(0)
	}
	h.crashLanding(h.geo.LBA(2, 0), h.geo.LBA(2, 1))
	if res := h.reopen(); res.durable != 1 {
		t.Fatalf("recovered to LSN %d, want 1", res.durable)
	}
	h.reopenSlotSegment()
	return h
}

// A power cut tears the header block of the round in flight by sectors, over chunk data.
func TestATornHeaderBlockOverChunkDataIsNotCorruption(t *testing.T) {
	for mask := range 256 {
		h := openOverSlotData(t)
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
			return lba != h.geo.LBA(2, 0) || mask&(1<<s) != 0
		})
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < 1 {
			t.Errorf("sectors %08b of the header landed: recovered to LSN %d, %v; want LSN 1 at least", mask, res.durable, res.err)
		}
	}
}
