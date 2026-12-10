package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A relog read error that lasts a few tries and then clears must not stall the disk: once the
// backoff puts the next try past the room the log has left, the disk refuses writes, the
// written bytes that pace the retry stop, and the record is never tried again.
func TestARelogReadErrorThatClearsAfterAFewTriesDoesNotStallTheDisk(t *testing.T) {
	t.Parallel()
	for _, tries := range []int{1, 2, 3, 4} {
		t.Run(fmt.Sprint(tries), func(t *testing.T) {
			t.Parallel()
			x := newHeldRun(t)
			at, failed := x.dataLBA(), 0
			x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
				hit := failed < tries && covers(op, at)
				if hit {
					failed++
				}
				return hit
			}})
			x.writes(t, int(x.geo.SegmentCount*x.geo.SegmentBlocks)/5*4)
			if failed != tries {
				t.Fatalf("%d tries: the relog read the held write's blocks %d times", tries, failed)
			}
			if f := x.h.s.ReplayFloor(); f.LagBytes >= 2*f.WindowBytes {
				t.Fatalf("%d tries: replay floor %+v lags past two windows after the error cleared", tries, f)
			}
		})
	}
}
