package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device whose first chunk client, a term's purger or its sweeper, saw a pool before it split makes the next one after:
// a punch that waits for a PG whose disk is down still holds up none to another PG.
func TestADevicesNextChunkClientKeepsWhatTheLastKnewOfASplitPool(t *testing.T) {
	made := chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1}}}
	split := chunkstore.Table{Epoch: 2, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1, Split: 2}}}
	for _, m := range []chunkstore.Mark{chunkstore.MarkDown, chunkstore.MarkUp} {
		e := chunkstore.PGEntry{Members: []chunkstore.Member{{Disk: 1, Mark: m}}, Interval: 1, Activated: 1}
		made.Pools[0].PGs = append(made.Pools[0].PGs, e)
		split.Pools[0].PGs = append(split.Pools[0].PGs, e, e)
	}
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(1<<20, 0)}
	var out chunkstore.ClientOutput
	ph := purgeHost{addrs: []meta.DiskAddr{{Disk: 1, At: core.NodeID{Node: 1}}}}
	ph.newClient(chunkstore.ClientConfig{Session: 1, Incarnation: 1}).SetTable(ctx, made, &out)
	cl := ph.newClient(chunkstore.ClientConfig{Session: 1, Incarnation: 2, IDBase: purgeIDs})
	cl.SetTable(ctx, split, &out)
	punch := func(pg uint32) (sent int) {
		f := chunkstore.File{Pool: 1, Volume: 1, Inode: 1}
		for core.PGIndexOf((core.ChunkID{Volume: 1, Inode: f.Inode}).Hash(), 2) != pg {
			f.Inode++
		}
		out.Reset()
		if err := cl.Punch(ctx, 1, f, 0, core.BlockSize, &out); err != nil {
			t.Fatal(err)
		}
		for _, a := range out.Actions {
			if k, err := chunkstore.Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && err == nil && k == chunkstore.KindPunch {
				sent++
			}
		}
		return sent
	}
	if punch(0) != 0 {
		t.Fatal("a punch went to a PG whose disk is down")
	}
	for i := range chunkstore.RequestWindow + 1 {
		if punch(1) != 1 {
			t.Fatalf("punch %d to a healthy PG waits behind one to a PG whose disk is down", i+1)
		}
	}
}
