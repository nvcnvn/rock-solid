package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Recovery marks records 3, 4 and 5 in doubt and crashes before its second write, its third, or
// its flush, with each mark written before then landed whole, not at all, or torn (half its
// sectors): the next replay keeps 1 and 2 and reports 3, 4 and 5 in doubt, whatever landed.
func TestACrashBetweenMarksKeepsEveryRecordInDoubt(t *testing.T) {
	for at := 2; at <= 4; at++ {
		combos := 1
		for range at - 1 {
			combos *= 3
		}
		for c := range combos {
			cfg := testConfig(0)
			cfg.CommitDepth = 3
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(2)
			for i := 2; i < 5; i++ {
				h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
			}
			h.stepWrites()
			h.crashLanding(71, 72, 74, 75, 76, 77, 78, 79)
			var written []core.LBA
			crashed, opened := false, false
			res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
				if crashed || (a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync) {
					return false
				}
				if !opened {
					opened = true
					return false
				}
				if len(written)+1 < at {
					if a.Kind != core.ActDiskWrite {
						t.Fatalf("recovery flushed after %d writes, want 3 marks first", len(written))
					}
					written = append(written, a.LBA)
					return false
				}
				crashed = true
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
					k := slices.Index(written, lba)
					if k < 0 {
						return false
					}
					switch fate := c / pow3(k) % 3; fate {
					case 0:
						return true
					case 1:
						return false
					}
					return s < 4
				})
				return true
			})
			if !crashed {
				t.Fatalf("crash before action %d, combo %d: recovery ended first", at, c)
			}
			if res.err != nil {
				t.Fatalf("crash before action %d, combo %d (marks at %v): %v", at, c, written, res.err)
			}
			h.wantLSNs(res, lsnRange(1, 2))
			if got := doubtedVersions(res); !slices.Equal(got, []uint64{3, 4, 5}) {
				t.Fatalf("crash before action %d, combo %d (marks at %v): doubted versions %v, want [3 4 5]", at, c, written, got)
			}
		}
	}
}

func pow3(k int) int {
	p := 1
	for range k {
		p *= 3
	}
	return p
}
