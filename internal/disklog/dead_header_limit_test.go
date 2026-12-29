package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// LSN 2 alone is in the cold lane. The first start cannot read its header nor the block behind the newest record, and leaves a dead header of it at both. At
// the second its own one reads as zeros. The other stands for it up to four commit_depths of LSNs past it; one further on, that start refuses the disk with
// nothing written. Every later start opens it. Meanwhile replay holds no more than four commit_depths of records, however many lie behind.
// The first start is an older release's: one's first record now goes over the dead header behind the newest record, as any later write there does.
func TestADeadHeaderStandsForItsLSNUpToFourCommitDepthsPastIt(t *testing.T) {
	for _, depth := range []uint64{1, 2, 4} {
		for _, past := range []uint64{4*depth - 1, 4 * depth, 4*depth + 1, 12 * depth} {
			t.Run(fmt.Sprintf("commit_depth %d, %d LSNs past", depth, past), func(t *testing.T) {
				cfg := older(testConfig(0))
				cfg.CommitDepth = int(depth)
				h := slotHarness(t, 1024, 12, cfg)
				h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
				h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
				newest := 2 + past
				for l := uint64(3); l <= newest; l++ {
					h.put(disklog.Hot, h.chunkWrite(uint32(l), 0, 1, l))
				}
				at, lost := placesOf(h), []uint64{2}
				h.crashLanding()
				heal := h.failReads(at[2], at[newest]+2)
				if one := h.recover(disklog.ModeOpen); one.err != nil || !slices.Equal(lostLSNs(one), lost) {
					t.Fatalf("start 1: %v; want LSN 2 lost", one)
				}
				heal()
				h.crashLanding()
				h.wrong = map[core.LBA][]byte{at[2]: make([]byte, core.BlockSize)}
				most := 0
				two, _ := h.recoverOnce(disklog.ModeOpen, func(core.Action) bool {
					most = max(most, disklog.HeldRecords(h.rec))
					return false
				})
				if most > 4*int(depth) {
					t.Errorf("start 2 held %d records", most)
				}
				clear(h.wrong)
				if opens := past <= 4*depth; (two.err == nil) != opens || !opens && len(two.wrote) > 0 {
					t.Fatalf("start 2: %v, wrote %v; want it open: %v", two, two.wrote, opens)
				}
				h.crashLanding()
				if three := h.recover(disklog.ModeOpen); three.err != nil || !slices.Equal(lostLSNs(three), lost) || !three.holds(uint32(newest)) {
					t.Fatalf("start 2: %v\nstart 3: %v; want LSN 2 lost and the rest held", two, three)
				}
			})
		}
	}
}
