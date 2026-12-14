package node

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device whose loop's pool is a block short of its log's recovery fails its disk at start, and
// its facts' error names both sizes.
func TestADeviceWhosePoolIsShortOfItsRecoveryNamesBothSizes(t *testing.T) {
	need := int(disklog.RecoveryBytes(storetest.Config().Log))
	r := newDevRun(t, sim.NewDisk(devBlocks))
	r.ctx.Pool = sim.NewPool(need-core.BlockSize, 0)
	r.start(1)
	r.settle()
	var f ops.Facts
	r.d.Facts(&r.ctx, &f)
	want := fmt.Sprintf("the pool holds %d KiB, recovery takes %d KiB", (need-core.BlockSize)>>10, need>>10)
	if len(f.Disks) != 1 || !strings.Contains(f.Disks[0].Error, want) {
		t.Fatalf("disks %+v, want an error naming %q", f.Disks, want)
	}
}
