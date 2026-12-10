package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func doubtedVersions(res *recovered) []uint64 {
	var vs []uint64
	for _, e := range res.doubted {
		vs = append(vs, e.Version)
	}
	slices.Sort(vs)
	return slices.Compact(vs)
}

// A record replay drops in doubt is marked so in place, and every later restart reports its write
// in doubt again, before and after the log writes past it, rather than finding a blank there.
func TestARecordDroppedInDoubtIsInDoubtAtEveryLaterRestart(t *testing.T) {
	h := rotLog(t)
	h.disk.StickyBad(22, 22, sim.FailIO)
	h.crashLanding()
	for range 2 {
		res := h.reopen()
		h.wantLSNs(res, lsnRange(1, 4))
		if got := doubtedVersions(res); !slices.Equal(got, []uint64{5}) {
			t.Fatalf("doubted versions %v, want [5]", got)
		}
		h.crashLanding()
	}
	h.reopen()
	h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	res := h.reopen()
	h.wantLSNs(res, lsnRange(1, 5))
	if got := doubtedVersions(res); !slices.Equal(got, []uint64{5}) {
		t.Fatalf("after a write past the mark: doubted versions %v, want [5]", got)
	}
}

// Recovery marks records 3, 4 and 5 in doubt (3 torn, 4 and 5 after it) and crashes with only 3's
// mark landed: the next replay passes that mark and drops 4 and 5 as following it, in doubt still.
func TestARecordAfterAMarkInDoubtIsInDoubt(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 3
	h := formatted(t, gib, cfg)
	h.twoBlockWrites(2)
	for i := 2; i < 5; i++ {
		h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
	}
	h.stepWrites()
	h.crashLanding(71, 72, 74, 75, 76, 77, 78, 79)
	crashed := false
	res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
		if crashed || a.Kind != core.ActDiskFsync {
			return false
		}
		crashed = true
		h.crashLanding(71)
		return true
	})
	if !crashed {
		t.Fatal("recovery issued no flush after its marks")
	}
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 2))
	if got := doubtedVersions(res); !slices.Equal(got, []uint64{3, 4, 5}) {
		t.Fatalf("doubted versions %v, want [3 4 5]", got)
	}
}

// With DoubtInMemory (epoch's neg-doubt-in-memory), recovery erases the record it drops in doubt,
// and the next restart reports nothing in doubt: the second crash forgets the version.
func TestDoubtInMemoryForgetsTheVersionAtASecondCrash(t *testing.T) {
	h := rotLog(t)
	h.cfg.Plants.DoubtInMemory = true
	h.disk.StickyBad(22, 22, sim.FailIO)
	h.crashLanding()
	if got := doubtedVersions(h.reopen()); !slices.Equal(got, []uint64{5}) {
		t.Fatalf("first restart: doubted versions %v, want [5]", got)
	}
	h.crashLanding()
	if got := doubtedVersions(h.reopen()); len(got) != 0 {
		t.Fatalf("second restart: doubted versions %v, want none with the plant", got)
	}
}
