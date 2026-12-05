package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// stallConfig never makes a checkpoint due on its own, so only a stall can begin one.
func stallConfig() Config {
	cfg := testConfig()
	cfg.Log.NoReserve, cfg.Log.Reserve = false, 8
	cfg.CleanFree = 4
	return cfg
}

// Overwrites leave every segment dead but past the replay floor, as no checkpoint is due: the
// store checkpoints on the stall, names the manifest, and the cleaner frees them.
func TestAStallWithEverySegmentPastTheReplayFloorCheckpointsAndGoesOn(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), cleanGeo)
	r := core.NewRand(7)
	for i := range 4 * int(cleanGeo.SegmentCount*cleanGeo.SegmentBlocks) {
		data := make([]byte, core.BlockSize)
		r.Fill(data)
		id := h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*core.BlockSize, data, 0)
		h.settle()
		if err := h.reply(id).Err; err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
}

// Writes of new blocks fill the disk with segments the cleaner would gain nothing from, past the
// replay floor or not, so the stall begins no checkpoint and fails writes with NoSpace.
func TestAStallACheckpointCannotCureStopsTheStore(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), cleanGeo)
	for i := 0; ; i++ {
		if i == int(cleanGeo.SegmentCount*cleanGeo.SegmentBlocks) {
			t.Fatal("writes of new blocks never failed")
		}
		id := h.write(chunk(uint32(10+i/64)), uint32(i%64)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		h.settle()
		if err := h.reply(id).Err; errors.Is(err, disklog.ErrNoSpace) {
			break
		} else if err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if h.s.stallFor != 0 || h.s.checkpointing {
		t.Fatalf("a stall no checkpoint could cure began one for LSN %d", h.s.stallFor)
	}
}
