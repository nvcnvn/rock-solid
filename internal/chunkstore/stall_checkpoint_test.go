package chunkstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// stallGeo is a disk of 192 segments of 16 blocks, the room outside stallConfig's reserve a
// little under its replay window.
var stallGeo = disklog.Geometry{SegmentBlocks: 16, SegmentCount: 192}

// stallConfig runs stallGeo at the formula reserve with a replay window wider than the room
// outside it, so no checkpoint is due on its own and only a stall can begin one.
func stallConfig() Config {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = uint64(stallGeo.SegmentCount/3*stallGeo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(stallGeo.SegmentBlocks)
	cfg.CleanFree = 4
	return cfg
}

// Overwrites leave every segment dead but past the replay floor, as no checkpoint is due: the
// store checkpoints on the stall, names the manifest, and the cleaner frees them.
func TestAStallWithEverySegmentPastTheReplayFloorCheckpointsAndGoesOn(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), stallGeo)
	r := core.NewRand(7)
	for i := range int(stallGeo.SegmentCount * stallGeo.SegmentBlocks) {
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
	h := newHarnessOn(t, stallConfig(), stallGeo)
	for i := 0; ; i++ {
		if i == int(stallGeo.SegmentCount*stallGeo.SegmentBlocks) {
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

// The default log config scaled to a disk fits every disk of 256 MiB and up; a 255 MiB disk, on
// 32 KiB segments, leaves data 10% of it and is refused at format with the smallest disk that
// fits, as is a 256 MiB disk at the unscaled default config, whose two replay windows take more
// segments than lie outside its reserve. A reserve set directly is taken as it is.
func TestADiskTooSmallForItsLogReserveIsRefused(t *testing.T) {
	format := func(log disklog.Config, diskBytes uint64) error {
		ctx := core.Context{Now: 1, Raw: 2, Pool: sim.NewPool(16<<20, 0)}
		g, err := disklog.GeometryFor(diskBytes)
		if err != nil {
			t.Fatal(err)
		}
		var out Output
		_, err = Format(&ctx, Config{Log: log}, disklog.Superblock{LogID: 1, Geometry: g}, &out)
		return err
	}
	def := disklog.DefaultConfig()
	if err := format(def.ScaledTo(255<<20), 255<<20); !errors.Is(err, ErrDiskTooSmall) || !strings.Contains(err.Error(), "data 10% of the disk") || strings.Contains(err.Error(), "nothing cleanable") || !strings.Contains(err.Error(), "a disk of 256 MiB or more") {
		t.Fatalf("format of 255 MiB: %v", err)
	}
	for _, size := range []uint64{256 << 20, 300 << 20, 512 << 20, 1 << 30, 4 << 30} {
		if err := format(def.ScaledTo(size), size); err != nil {
			t.Fatalf("format of %d MiB at the scaled config: %v", size>>20, err)
		}
	}
	if err := format(def, 256<<20); !errors.Is(err, ErrDiskTooSmall) || !strings.Contains(err.Error(), "may fill 2067 with nothing cleanable") {
		t.Fatalf("format of 256 MiB at the unscaled config: %v", err)
	}
	def.Reserve = 16
	if err := format(def, 64<<20); err != nil {
		t.Fatalf("format of 64 MiB with the reserve set: %v", err)
	}
}
