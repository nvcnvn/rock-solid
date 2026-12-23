package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// A run check fails in a checkpoint and the store rebuilds its index from the log, which ends that
// checkpoint. The log served now is a new one, on which nothing failed, and the disk has room and is
// idle. The store takes the checkpoint it owes, so that a check failing later has the store rebuild
// its index again, as the first did, and does not stop the disk.
func TestAStoreRebuiltOnAnIdleDiskTakesTheCheckpointItOwes(t *testing.T) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	h := newHarness(t, cfg)
	h.s.plant.failCheck = true
	for i := 0; h.s.plant.failCheck; i++ {
		if i == 1000 {
			t.Fatal("no checkpoint began")
		}
		h.write(chunkC, uint32(i%16)*core.BlockSize, fill(core.BlockSize, byte(i)), 0)
		h.settle()
	}
	for !h.s.Serving() && h.step() {
	}
	h.settle()
	for range 100 {
		h.advance(1e9)
		h.s.OnLog(&h.ctx, nil, &h.out)
		h.take()
		h.settle()
	}
	t.Logf("idle for 100 s: %d bytes to replay, due %v, failed %v, retryAfter %v, %d segments free",
		h.s.log.ReplayBytes(), h.s.log.CheckpointDue(), h.s.failed, h.s.retryAfter, h.s.log.FreeSegments())
	if n := h.s.FillView().Checkpoints.Count; n != 0 {
		t.Errorf("explain disk would count %d checkpoints that failed, which its guide takes for a full disk", n)
	}
	if h.s.rebuilt {
		t.Errorf("no checkpoint ended since the rebuild")
	}
	h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	h.settle()
	if err := h.s.Err(); err != nil {
		t.Errorf("a second check that failed stopped the store: %v, a check %v", err, errors.Is(err, lsm.ErrCheck))
	}
}
