package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A drive answers each action of a format a second after the last: whatever the step, and on a disk with no trims, the format has
// waited no longer than since the drive's last answer.
func TestReviewFormatIdleCountsFromTheDrivesLastAnswer(t *testing.T) {
	const second = core.Tick(1e6)
	for _, size := range []uint64{16 << 20, 64 << 20, 68 << 20, 1 << 30} {
		geo, err := disklog.GeometryFor(size)
		if err != nil {
			t.Fatal(err)
		}
		h := blankHarness(t, size, 64<<20, testConfig(0))
		h.geo = geo
		h.ctx.Now = 100 * second
		if h.log, err = disklog.Format(&h.ctx, h.cfg, disklog.Superblock{LogID: testLogID, Geometry: geo}, h.formatIO(), &h.out); err != nil {
			t.Fatal(err)
		}
		h.own = h.pool.Live()
		h.absorb()
		wrong := 0
		for n := 0; len(h.pending) > 0; n++ {
			a := h.pending[0].act
			h.ctx.Now += second
			h.step(0)
			if idle := h.log.FormatIdle(h.ctx.Now, 0); idle != 0 {
				if wrong++; wrong <= 6 {
					t.Errorf("%d MiB, %d trims: right after answer %d, to %+v, the format has waited %d us", size>>20, h.formatTrims(), n+1, a.Kind, idle)
				}
			}
		}
		if !h.log.Formatted() {
			t.Fatalf("%d MiB: the format did not end", size>>20)
		}
	}
}
