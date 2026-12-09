package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Under commit_depth, records 4 (bad chunk block) and 5 (whole) are both dropped; both
// may have been acknowledged (5 only once 4 was), so both writes must be in doubt.
func TestEveryRecordPastTheTornOneIsInDoubt(t *testing.T) {
	for _, depth := range []int{2, 3} {
		t.Run(fmt.Sprint(depth), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = depth
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(3)
			for i := 3; i < 5; i++ {
				h.submit(disklog.Hot, h.chunkWrite(uint32(i), 0, 2, uint64(i+1)))
			}
			h.stepWrites()
			h.crashLanding(74, 75, 77, 78, 79)
			res := h.reopen()
			h.wantLSNs(res, lsnRange(1, 3))
			var vs []uint64
			for _, e := range res.doubted {
				vs = append(vs, e.Version)
			}
			if fmt.Sprint(vs) != "[4 5]" {
				t.Fatalf("doubted versions %v, want [4 5]", vs)
			}
		})
	}
}
