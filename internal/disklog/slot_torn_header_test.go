package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// openOverSlotData leaves chunk data at the first block of segment 2, free, as a power cut that lands a
// slot write and not its record does, and executes the write of the round that opens the segment next. The block is put
// on the disk by hand: this build gives a chunk that begins with a header's magic no slot, one before it did.
func openOverSlotData(t *testing.T, data []byte) *harness {
	t.Helper()
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	for len(h.pending) > 1 {
		h.step(0)
	}
	h.crashLanding(h.geo.LBA(2, 0), h.geo.LBA(2, 1))
	h.disk.Put(h.geo.LBA(2, 0), data[:core.BlockSize])
	if res := h.reopen(); res.durable != 1 {
		t.Fatalf("recovered to LSN %d, want 1", res.durable)
	}
	h.reopenSlotSegment()
	return h
}

// Chunk data that starts as a segment header does, or holds nothing past a short preamble, lies under a round in flight
// that opens its segment: a power cut that lands the round's record and not its segment header loses nothing
// acknowledged, and the log opens.
func TestChunkDataThatLooksLikeASegmentHeaderIsNotCorruption(t *testing.T) {
	magic := chunkData(2, 1)
	copy(magic, "RSOLIDSG")
	preamble := make([]byte, core.ChunkSize)
	copy(preamble, chunkData(2, 1)[:52])
	for i, data := range [][]byte{magic, preamble} {
		h := openOverSlotData(t, data)
		h.crashLanding(h.geo.LBA(2, 1), h.geo.LBA(2, 2))
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 1 {
			t.Errorf("%s: recovered to LSN %d, %v; want LSN 1", []string{"magic", "preamble"}[i], res.durable, res.err)
		}
	}
}

// A power cut tears the header block of the round in flight by sectors, over chunk data.
func TestATornHeaderBlockOverChunkDataIsNotCorruption(t *testing.T) {
	for mask := range 256 {
		h := openOverSlotData(t, chunkData(2, 1))
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
			return lba != h.geo.LBA(2, 0) || mask&(1<<s) != 0
		})
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable < 1 {
			t.Errorf("sectors %08b of the header landed: recovered to LSN %d, %v; want LSN 1 at least", mask, res.durable, res.err)
		}
	}
}
