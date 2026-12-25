package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A new drive whose first 64 MiB are still being read is about to be formatted and is no disk of the cluster yet: a node that
// does not count it lets a pool be sized without it.
func TestReviewTheHeartbeatCountsANewDriveBeforeItsFormatStarts(t *testing.T) {
	n, r := newRun(t, 1), newDevRun(t, sim.NewDisk(devBlocks))
	r.start(1)
	reads := 0
	for r.opened == nil {
		if a := r.work[0]; a.Kind == core.ActDiskRead && uint64(a.LBA) < disklog.StartBytes/core.BlockSize && diskFacts(r).State == "recovering" {
			if nr := n.report(); reads == 0 && nr.Formatting+uint32(len(nr.Opened)+len(nr.Failed)) == 0 {
				t.Errorf("the node's report says nothing of a drive that is neither opened nor failed: %+v", nr)
			}
			reads++
		}
		if !r.step() {
			t.Fatal("the drive never opened")
		}
		if o, ok := r.out.Clone(); ok {
			n.n.Take(&n.ctx, 7, &o, &n.out)
		}
	}
	t.Logf("%d reads before the format", reads)
	r.pagesBack()
}
