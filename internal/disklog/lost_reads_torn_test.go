package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 2. LSN 2 has a rotted data block and LSN 3, behind it, a rotted header that names LSN 2 durable, so a start calls both lost, and
// writes over the places that may have held them, one of them that of LSN 4, a round in flight half a header of which landed. Wherever a
// power cut ends that start, the next ones call LSNs 2 and 3 lost and nothing else: LSN 4 was never acknowledged.
func TestAStartCutOverALostRecordThatReadsTornLosesNoRoundInFlight(t *testing.T) {
	d := &tornDisk{depth: 2, acked: "ddd", flight: "s", lanes: "hh", land: []int{6}, rot: [3]rotKind{rotNone, rotData, rotSector}}
	h, im, ok := d.build(t)
	if !ok {
		t.Fatal("the rounds did not go out together")
	}
	for stop := 1; stop <= 5; stop++ {
		for landed := range 1 << (stop - 1) {
			h.load(im)
			n := 0
			h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < stop {
					return false
				}
				h.disk.Crash(func(i int, _ core.LBA) bool { return landed>>i&1 != 0 })
				return true
			})
			for start := 1; start <= 3; start++ {
				if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2, 3}) {
					t.Fatalf("first start cut at its write or flush %d, writes %b before it landed, start %d after it: %v; want LSNs 2 and 3 lost", stop, landed, start, res)
				}
				h.crashLanding()
			}
		}
	}
}
