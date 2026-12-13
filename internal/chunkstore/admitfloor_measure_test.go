package chunkstore

import (
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func init() {
	admitFloorWindows, _ = strconv.ParseFloat(os.Getenv("ADMIT_FLOOR"), 64)
	admitQuarter = os.Getenv("ADMIT_QUARTER") != ""
	if k, err := strconv.Atoi(os.Getenv("ADMIT_KEEP")); err == nil {
		admitFloorKeep = k
	}
}

func TestAdmitFloorMeasure(t *testing.T) {
	if os.Getenv("ADMIT_MEASURE") == "" {
		t.Skip()
	}
	seeds.Run(t, 0, 1, func(seed uint64) {
		for _, fill := range []float64{0.9, 0.95} {
			res := fullRun(fill).run(t, seed)
			w := slices.Clone(res.waits)
			slices.Sort(w)
			t.Logf("MEASURE keep=%d floor=%s quarter=%t seed=%d fill=%.0f p50=%.1f p99=%.1f max=%.1f fewest=%d zero=%.3f%% slowed=%.1f%% noSpace=%d starved=%d n=%d total=%.1f",
				admitFloorKeep, os.Getenv("ADMIT_FLOOR"), admitQuarter, seed, 100*fill, float64(w[len(w)/2])/1e3, float64(p99(res.waits))/1e3, float64(res.slowest)/1e3,
				res.fewest, 100*float64(res.zero)/float64(res.total), 100*float64(res.slowed)/float64(res.total), res.noSpace, res.starved, len(w), float64(res.total)/1e6)
		}
	})
}
