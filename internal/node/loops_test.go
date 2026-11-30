package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device's loop keeps what the node hands it before its first membership, the voter the node
// last moved to and the newest placement table and delta, and its Device starts with them.
func TestADeviceStartsWithWhatTheNodeHandedItBefore(t *testing.T) {
	ctx := core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(16<<20, 0)}
	dl := DeviceLoop{Cfg: DeviceConfig{Device: 7, Blocks: devBlocks, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl}}
	at := core.NodeID{Node: 9}
	for _, o := range []Output{{Moved: true, Ctl: at}, {Table: &chunkstore.Table{Epoch: 4}}, {Table: &chunkstore.Table{Epoch: 3}}, {Delta: &chunkstore.Delta{Epoch: 5}}} {
		if dl.Take(&ctx, &o) {
			t.Fatalf("%+v started the device before a membership", o)
		}
	}
	if !dl.Take(&ctx, &Output{Member: true}) {
		t.Fatal("the first membership did not start the device")
	}
	if d := dl.D; d.auth != at || d.table.Epoch != 4 || d.dropped != 5 {
		t.Fatalf("the device started reporting to %+v on epoch %d, a delta of epoch %d dropped", d.auth, d.table.Epoch, d.dropped)
	}
}
