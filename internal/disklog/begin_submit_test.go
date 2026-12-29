package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// An item submitted before Begin, or while the log is held across it, begins the log: the start's own record goes first, with no entries, and the item behind it is answered.
func TestAnItemSubmittedFirstBeginsTheLogAndIsAnswered(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2 // A second round has room beside the start's own, and waits all the same.
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.crashLanding()
		h.unbegun = true
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Fatal(res)
		}
		if held {
			h.log.Hold()
		}
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
		h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
		if held {
			h.log.Release(&h.ctx, &h.out)
			h.absorb()
		}
		h.run()
		if n := len(h.tickets.unanswered); n != 0 {
			t.Errorf("held %v: the item is never answered, the log is at LSN %d", held, h.log.DurableLSN())
		}
		h.crashLanding()
		h.unbegun = false
		if res := h.recover(disklog.ModeOpen); res.err != nil || len(res.raw) < 3 || len(res.raw[1].Entries) != 0 || len(res.raw[2].Entries) == 0 {
			t.Errorf("held %v: the start's own record carries the item: %v", held, res)
		}
	}
}

// The start's own record fails with no item behind it, so no item's answer can say so: the log says that the recovery failed.
func TestAStartWhoseFirstRecordFailsSaysSo(t *testing.T) {
	t.Parallel()
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(1)
	h.crashLanding()
	h.unbegun = true
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatal(res)
	}
	h.failWhen = func(core.Action) core.DiskError { return core.DiskIO }
	h.log.Begin(&h.ctx, &h.out)
	h.absorb()
	h.run()
	i := slices.IndexFunc(h.events, func(ev disklog.Event) bool { return ev.Kind == disklog.RecoveryFailed })
	if i < 0 || !errors.Is(h.events[i].Err, core.DiskIO) {
		t.Fatalf("the events are %+v, want RecoveryFailed on Disk(Io)", h.events)
	}
}
