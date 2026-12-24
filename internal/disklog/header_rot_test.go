package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// A landed segment header that rotted since still shows as one, by its log ID, or by its index with its magic or the
// zeros behind its fields, so the acknowledged record behind it is reported, not dropped, though no later header
// names it durable.
func TestAHeaderWithMagicAndLogIDRottedIsCorruption(t *testing.T) {
	type flip struct {
		at   int
		mask byte
	}
	garbled := func(n int) (fs []flip) {
		for i := range n {
			fs = append(fs, flip{i, byte(1 + (i*37+11)%255)})
		}
		return fs
	}
	for name, flips := range map[string][]flip{
		"the magic":                {{0, 0x10}},
		"the log ID":               {{20, 0x10}},
		"the sequence":             {{24, 0x10}},
		"the magic and log ID":     {{0, 0x10}, {16, 0x10}},
		"the magic and the zeros":  {{0, 0x10}, {100, 0x10}},
		"the log ID and the zeros": {{16, 0x10}, {100, 0x10}},
		"the first 24 bytes":       garbled(24),
	} {
		t.Run(name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.submit(disklog.Hot, h.write(1, 1, 1))
			h.run()
			h.submit(disklog.Cold, h.write(7, 1, 7))
			h.run()
			acked := h.log.DurableLSN()
			for _, f := range flips {
				disklogtest.RotHeader(h.disk, h.geo.LBA(2, 0), f.at, f.mask)
			}
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < acked {
				t.Fatalf("acknowledged to LSN %d, opened at LSN %d and said nothing", acked, res.durable)
			}
		})
	}
}

// Damage past recognition to the header of the log's last round, its 52 bytes garbled whole, leaves what a power cut
// that kept it from landing does: the disk opens without the round either way, and recovery says so, at each start
// until the log has gone on past the round's LSN. One whose header landed and whose record did not was never
// acknowledged, and is dropped without a word.
func TestARoundDroppedUnderNoHeaderIsReported(t *testing.T) {
	garbled := make([]byte, core.BlockSize)
	copy(garbled, chunkData(9, 1)[:52])
	for name, block0 := range map[string][]byte{
		"zeros":                  make([]byte, core.BlockSize),
		"chunk data":             chunkData(9, 1)[:core.BlockSize],
		"a header garbled whole": garbled,
	} {
		t.Run(name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.submit(disklog.Hot, h.write(1, 1, 1))
			h.run()
			h.submit(disklog.Cold, h.write(7, 1, 7))
			h.run()
			h.disk.Put(h.geo.LBA(2, 0), block0)
			h.crashLanding()
			if res := h.reopen(); res.durable != 1 || res.headerless != 2 {
				t.Fatalf("opened at LSN %d, reporting LSN %d dropped under no header; want 1 and 2", res.durable, res.headerless)
			}
			h.crashLanding()
			if res := h.reopen(); res.durable != 1 || res.headerless != 2 {
				t.Fatalf("a restart before any other round: opened at LSN %d, reporting LSN %d; want 1 and 2", res.durable, res.headerless)
			}
			h.submit(disklog.Hot, h.write(1, 1, 2))
			h.run()
			h.crashLanding()
			if res := h.reopen(); res.durable != 2 || res.headerless != 0 {
				t.Fatalf("a restart once LSN 2 was given out again: opened at LSN %d, reporting LSN %d; want 2 and none", res.durable, res.headerless)
			}
		})
	}
	h := openOverSlotData(t, chunkData(2, 1))
	h.crashLanding(h.geo.LBA(2, 0))
	if res := h.reopen(); res.durable != 1 || res.headerless != 0 {
		t.Fatalf("a torn record under its header: opened at LSN %d, reporting LSN %d; want 1 and none", res.durable, res.headerless)
	}
}
