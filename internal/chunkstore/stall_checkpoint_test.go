package chunkstore

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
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

// Issue #543: overwrites of 20 blocks, two records each, leave every segment dead but past the replay floor, on a
// disk with no checkpoint due. The stall's checkpoint passes them, and one record takes the last segment the reserve
// lends to name its manifest; the rest of the write finds no room until that header is durable and the cleaner frees
// the dead segments. No write fails with NoSpace on a disk that holds 40 live blocks.
func TestAWriteWaitsForTheHeaderThatLetsTheCleanerFreeDeadSegments(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), stallGeo)
	for i := range int(stallGeo.SegmentCount*stallGeo.SegmentBlocks) / 10 {
		id := h.write(chunk(1+uint32(i%2)), 0, fill(20*core.BlockSize, byte(i)), 0)
		h.settle()
		if err := h.reply(id).Err; err != nil {
			t.Fatalf("write %d of 20 blocks over dead ones: %v, %d segments free outside the reserve", i, err, h.s.log.FreeOutsideReserve())
		}
	}
}

// A checkpoint failed before the stall, and the stall makes nothing durable that would end the
// wait a failed checkpoint sets (retryAfter, set by hand before each write here rather than by
// failing one): the stall's one checkpoint per floor target still begins, or every segment past
// the floor stays uncleanable and the writes fail with NoSpace.
func TestAStallAfterAFailedCheckpointStillCheckpoints(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), stallGeo)
	r := core.NewRand(7)
	began := 0
	for i := range int(stallGeo.SegmentCount * stallGeo.SegmentBlocks) {
		data := make([]byte, core.BlockSize)
		r.Fill(data)
		h.s.retryAfter = !h.s.checkpointing
		was := h.s.stallFor
		id := h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*core.BlockSize, data, 0)
		h.settle()
		if err := h.reply(id).Err; err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if h.s.stallFor != was {
			began++
		}
	}
	if began == 0 {
		t.Fatal("no stall began a checkpoint")
	}
}

// Writes of new blocks fill the disk with segments the cleaner would gain nothing from, past the
// replay floor or not, so the stall begins no checkpoint and fails writes with NoSpace.
func TestAStallACheckpointCannotCureBeginsNoCheckpoint(t *testing.T) {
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

// Writes of new blocks fill the disk until a decision has no room even in the reserve segment lent
// to decisions: until then each decision after a write failed for room still persists; the one that
// fails makes the store Full, a decision's persist then fails at once with NoSpace rather than
// waiting, and PeerState still answers.
func TestAFullStoreFailsAPersistAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, stallConfig(), stallGeo)
	i := 0
	fillUp := func() {
		for ; ; i++ {
			if i == int(stallGeo.SegmentCount*stallGeo.SegmentBlocks) {
				t.Fatal("writes of new blocks never failed")
			}
			id := h.write(chunk(uint32(10+i/64)), uint32(i%64)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
			h.settle()
			if err := h.reply(id).Err; errors.Is(err, disklog.ErrNoSpace) {
				return
			} else if err != nil {
				t.Fatalf("write %d: %v", i, err)
			}
		}
	}
	k := uint32(1)
	for ; ; k++ {
		if k == 8 {
			t.Fatalf("%d decisions persisted, none failed for room", k-1)
		}
		fillUp()
		if h.s.Full() {
			t.Fatalf("full before decision %d failed", k)
		}
		id := h.persist(0, 1, k, nil)
		h.settle()
		if err := h.reply(id).Err; errors.Is(err, disklog.ErrNoSpace) {
			break
		} else if err != nil {
			t.Fatalf("decision %d: %v", k, err)
		}
	}
	if k < 3 || !h.s.Full() {
		t.Fatalf("decision %d failed for room, the store full %v: want one in the open segment and one in the lent segment first", k, h.s.Full())
	}
	id := h.persist(0, 1, k+1, nil)
	if err := h.reply(id).Err; !errors.Is(err, disklog.ErrNoSpace) {
		t.Fatalf("a full store's persist answered %v at once, want NoSpace", err)
	}
	if _, decided := h.peerState(0, 1); decided != k-1 {
		t.Fatalf("a full store reports decision %d, want %d", decided, k-1)
	}
}

// An index rebuild closes the log while a checkpoint still has a piece out, which fails the
// checkpoint and sets the wait a failed one sets until a round is durable; the recovered log
// already holds twice its replay window after the newest manifest, so ordinary writes wait for a
// checkpoint and no round can end that wait. Every write taken after the rebuild is still
// answered OK.
func TestWritesAfterARebuildThatFailedACheckpointAreAnswered(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 16 * core.BlockSize
	h := newHarness(t, cfg)
	for i := 0; !h.s.checkpointing || !h.s.inPiece || h.s.log.ReplayBytes() < 2*cfg.Log.MaxReplayBytes; i++ {
		if i == 2000 {
			t.Fatal("no checkpoint had a piece out with the log twice its replay window behind")
		}
		h.write(chunkC, uint32(i%8)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		h.step()
	}
	h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	for !h.s.Serving() && h.step() {
	}
	if !h.s.Serving() {
		t.Fatalf("the rebuild never served: %v", h.s.Err())
	}
	var ids []uint64
	for i := range 4 {
		ids = append(ids, h.write(chunkC, uint32(i)*core.BlockSize, fill(core.BlockSize, 0xa0+byte(i)), 0))
	}
	h.settle()
	for _, id := range ids {
		if r, ok := h.replies[id]; !ok || r.Err != nil {
			t.Fatalf("write %d after the rebuild: answered %v, %v", id, ok, r.Err)
		}
	}
}
