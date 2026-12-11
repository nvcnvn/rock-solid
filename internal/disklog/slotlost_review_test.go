package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A checkpoint begun after the store frees the held slot segment's last slot, but before the
// slot's release turns the segment used and empty, snapshots its row as free. A store's step
// checkpoint carries the replay point of the manifest the restart loaded, before the lost record,
// so the next restart replays over the lost LSN with the segment listed free and fails.
func TestAWindowCheckpointKeepsAHeldSlotSegmentUsed(t *testing.T) {
	for _, release := range []bool{true, false} {
		h, lost := lostInASlotSegment(t)
		if release {
			h.submit(disklog.Hot, h.write(19, 1, 19))
			h.run()
		}
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: runOwner, ReplayLSN: lost.LSN - 1}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		h.nameManifest()
		if u, _ := h.log.Usage(2); u.State != disklog.SegmentUsed || h.log.Cleanable(2) {
			t.Fatalf("release first %v: segment 2 %+v, cleanable %v", release, u, h.log.Cleanable(2))
		}
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.lost != lost.LSN {
			t.Fatalf("release first %v: restart: %v, lost %d, want %d", release, res.err, res.lost, lost.LSN)
		}
	}
}

// Once the hold ends, the cleaner frees the used and empty segment, and a restart before or after
// its TRIM opens.
func TestAHeldSlotSegmentIsFreedByTheCleaner(t *testing.T) {
	for _, trimmed := range []bool{false, true} {
		h, _ := lostInASlotSegment(t)
		h.submit(disklog.Hot, h.write(19, 1, 19))
		h.run()
		b := h.checkpointRuns(nil, 1)
		b = h.checkpointRuns(b.runs, 0)
		h.nameManifest()
		h.holdTrims = !trimmed
		if err := h.log.Free(&h.ctx, 2, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.checkpointRuns(b.runs, 0)
		h.nameManifest()
		h.run()
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatalf("trimmed %v: restart: %v", trimmed, res.err)
		}
	}
}
