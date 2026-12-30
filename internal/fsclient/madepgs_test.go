package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A mount older than its pool's split takes a new session, as after a fence. A write to a PG whose disk is down waits, and
// still holds up none to another PG, though the table no longer tells how many PGs the pool was made with.
func TestAMountsNewSessionKeepsWhatItKnewOfASplitPool(t *testing.T) {
	const vol = 9
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	out := &MountOutput{}
	made := runTable()
	made.Pools[0].PGs[0].Members[0].Mark = chunkstore.MarkDown
	split := made
	split.Epoch++
	split.Pools = []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1, Split: split.Epoch}}
	for _, e := range made.Pools[0].PGs {
		split.Pools[0].PGs = append(split.Pools[0].PGs, e, e)
	}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	g.SetMembership(ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, out)
	g.SetTable(ctx, &made, nil, out)
	g.SetTable(ctx, &split, nil, out)
	// The new session has a lease once a table shows the old one gone.
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 9, Live: []uint64{8}})
	g.SetSession(ctx, 8, meta.SessionLease, out)
	punch := func(pg uint32) (sent int) {
		f := chunkstore.File{Pool: 1, Volume: vol, Inode: 2}
		for core.PGIndexOf((core.ChunkID{Volume: vol, Inode: f.Inode}).Hash(), 4) != pg {
			f.Inode++
		}
		out.Reset()
		g.chunked(ctx, func(o *chunkstore.ClientOutput) {
			if err := g.cl.Punch(ctx, 1, f, 0, core.BlockSize, o); err != nil {
				t.Fatal(err)
			}
		})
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
