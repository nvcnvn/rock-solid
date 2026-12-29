package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A PG whose primary's disk stood still through a metadata restore, and restarted since, names the disk peering waits for in its facts.
func TestADisksFactsNameTheDiskAPGWaitsForAfterARestore(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	d := writing(newDevRun(t, disk))
	for i := range uint64(2) {
		d.answer(chunkstore.SessionTable{Version: 3 + i, Next: 6, Live: []uint64{5}, Purgers: 1 + i})
		d.take()
		d.settle()
	}
	d = writing(newDevRun(t, disk))
	d.out.Reset()
	members := []chunkstore.Member{{Disk: 5}, {Disk: 6}}
	d.d.Table(&d.ctx, &chunkstore.Table{Epoch: 3, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 2, MinLive: 1,
		PGs: []chunkstore.PGEntry{{Members: []chunkstore.Member{{Disk: 5}, {Disk: 6, Mark: chunkstore.MarkDown}}, Interval: 2, Activated: 1,
			Past: []chunkstore.PastInterval{{Interval: 1, MinLive: 1, Members: members}}},
			{Members: []chunkstore.Member{{Disk: 6}, {Disk: 5}}, Interval: 1, Activated: 1}}}}}, &d.out)
	d.take()
	d.settle()
	var f ops.Facts
	d.d.Facts(&d.ctx, &f)
	if m := f.Members[0]; m.PG != 0 || m.State != "peering" || !slices.Equal(m.PeerHeld, []uint32{6}) {
		t.Errorf("PG 1.0: %+v; want it peering, held for disk 6", m)
	}
}
