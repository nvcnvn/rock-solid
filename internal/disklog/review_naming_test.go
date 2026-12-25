package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// namingStall is a log with none free outside its reserve and one segment lent, whose second manifest wants naming.
func namingStall(t *testing.T, depth int) (*harness, func(finish bool)) {
	cfg := disklog.DefaultConfig()
	cfg.CommitDepth = depth
	cfg.MaxReplayBytes, cfg.CompactionStepBytes = 8*core.BlockSize, core.BlockSize
	h := formatted(t, 72*core.BlockSize, cfg)
	for i := range 6 {
		h.put(disklog.Hot, h.write(uint32(i), 1, uint64(i)))
	}
	checkpoint := func(finish bool) {
		t.Helper()
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: h.log.DurableLSN()}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		if finish {
			h.run()
		}
	}
	checkpoint(true)
	h.log.NameNewestIfRoom()
	h.put(disklog.Hot, h.write(6, 1, 6))
	checkpoint(true)
	h.log.NameNewestIfRoom()
	h.victim = true
	return h, checkpoint
}

// The write or the flush of the header that names the manifest fails: the record that waited for it is answered.
func TestReviewARecordWaitingForAHeaderThatFailsIsAnswered(t *testing.T) {
	for _, kind := range []core.ActionKind{core.ActDiskWrite, core.ActDiskFsync} {
		h, _ := namingStall(t, 1)
		h.submit(disklog.Hot, h.write(7, 1, 7))
		tk := h.submit(disklog.Cold, h.write(8, 1, 8))
		if h.log.Stalled() {
			t.Fatal("the record does not wait for the header")
		}
		h.failWhen = func(a core.Action) core.DiskError {
			if a.Kind == kind {
				return core.DiskIO
			}
			return core.DiskOK
		}
		h.run()
		answered := false
		for _, ev := range h.events {
			answered = answered || ev.Kind == disklog.Failed && slices.Contains(ev.Tickets, tk)
		}
		if !answered || h.log.Err() == nil {
			t.Errorf("action %v failed: the waiting record answered %v, the log's error %v", kind, answered, h.log.Err())
		}
	}
}

// With no segment free at all, a checkpoint that finds no room beside a record that waits: the checkpoint fails, the owner's
// call returns, and the record is answered once the header is durable.
func TestReviewACheckpointWithNoRoomBesideAWaitingRecordEnds(t *testing.T) {
	h, checkpoint := namingStall(t, 1)
	for i := 0; h.log.FreeSegments() > 1; i++ {
		if i > 200 {
			t.Skipf("%d segments stay free however many manifests no header names", h.log.FreeSegments())
		}
		checkpoint(true)
	}
	h.log.NameNewestIfRoom()
	h.submit(disklog.Hot, h.write(7, 1, 7))
	h.submit(disklog.Cold, h.write(8, 1, 8))
	checkpoint(false)
	t.Logf("%d free, checkpoint stalled %v, stalled %v, %d actions out", h.log.FreeSegments(), h.log.CheckpointStalled(), h.log.Stalled(), len(h.pending))
	if !h.log.CheckpointStalled() || len(h.pending) == 0 {
		t.Fatal("the checkpoint has room, or no header is on its way")
	}
	h.log.FailStalled(&h.ctx, &h.out)
	h.absorb()
	h.run()
	if h.log.Stalled() {
		h.log.FailStalled(&h.ctx, &h.out)
		h.absorb()
		h.run()
	}
	if h.log.Stalled() || len(h.pending) > 0 {
		t.Fatal("a record still waits with nothing on its way")
	}
}

// With two rounds in flight, which no daemon sets, a newer manifest is wanted named while the header naming the one before is on its way from the last lent segment.
func TestReviewASecondNamingWhileTheFirstHeaderIsOnItsWay(t *testing.T) {
	h, checkpoint := namingStall(t, 2)
	checkpoint(false)
	h.submit(disklog.Hot, h.write(7, 1, 7))
	sent := len(h.pending)
	was := h.log.NewestReplay()
	for m := h.log.Manifest(); h.log.Manifest() == m && len(h.pending) > 0; {
		h.step(0)
	}
	h.log.NameNewestIfRoom()
	h.submit(disklog.Cold, h.write(8, 1, 8))
	t.Logf("%d actions were out, %d are; newest replay %d, was %d; space %+v; stalled %v", sent, len(h.pending), h.log.NewestReplay(), was, h.log.Space(), h.log.Stalled())
	onWay := len(h.pending) > 0
	if onWay && h.log.Stalled() {
		t.Error("the record is reported out of room while a header that moves the replay floor is on its way")
	}
}
