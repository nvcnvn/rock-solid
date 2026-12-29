package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Starts with few or no writes between them, power cuts at any action of a start or of the log, landing any sectors, second looks done or not, and no
// misread at all: the log never stops, and every acknowledged write is there.
func TestPowerCutsWithoutAMisreadNeverStopADisk(t *testing.T) {
	t.Parallel()
	empties := 0
	seeds.Run(t, 1, 60, func(seed uint64) {
		if err := noMisread(t, seed, &empties); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	if seeds.Default() && empties == 0 {
		t.Error("no segment began with the empty records of two starts")
	}
}

func noMisread(t *testing.T, seed uint64, empties *int) error {
	r := core.NewRand(sim.Salted(seed))
	cfg := testConfig(0)
	cfg.CommitDepth = int(r.Range(1, 4))
	cfg.NoTrim = r.Chance(1, 2)
	h := slotHarness(t, core.BlocksPerChunk, 12, cfg)
	acked, next := map[uint32]bool{}, uint32(0)
	land := func(int, core.LBA, int) bool { return r.Chance(1, 2) }
	stream := func() disklog.Stream { return []disklog.Stream{disklog.Hot, disklog.Cold}[r.Below(2)] }
	for n := range 12 {
		for range r.Below(3) {
			switch {
			case r.Chance(1, 4):
				h.run()
				h.checkpointAll()
			case r.Chance(1, 3):
				h.lookOne()
			case r.Chance(1, 2):
				next++
				h.put(stream(), h.chunkWrite(next, 0, 1, uint64(next)))
				acked[next] = true
			default:
				next++
				h.submit(stream(), h.chunkWrite(next, 0, 1, uint64(next)))
			}
			if err := h.log.Err(); err != nil {
				return fmt.Errorf("the log stops before start %d: %w", n, err)
			}
		}
		h.disk.CrashSectors(land)
		left := r.Below(60)
		res := h.recoverCrashing(disklog.ModeOpen, func(core.Action) bool {
			if left--; left != 0 {
				return false
			}
			h.disk.CrashSectors(land)
			return true
		})
		if res.err != nil || h.log.Err() != nil {
			return fmt.Errorf("start %d: %v, the log %w", n, res, h.log.Err())
		}
		for idx := range acked {
			if !res.holds(idx) && res.loaded.BaseLSN == 0 {
				return fmt.Errorf("start %d: write %d is gone: %v", n, idx, res)
			}
		}
		for s := uint32(1); s < h.geo.SegmentCount; s++ {
			if h.emptyRecordAt(s, 1) && h.emptyRecordAt(s, 2) {
				*empties++
			}
		}
	}
	h.submit(disklog.Hot, h.chunkWrite(next+1, 0, 1, 1))
	return h.allAnswered(nil)
}

func (h *harness) emptyRecordAt(seg, block uint32) bool {
	b := h.disk.Durable(h.geo.LBA(seg, block))
	return len(b) > entriesByte+4 && string(b[:4]) == "RSRC" && string(b[entriesByte:entriesByte+4]) == "\x00\x00\x00\x00"
}
