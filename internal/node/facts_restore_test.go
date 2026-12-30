package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A PG whose primary's disk logged a purge, stood still through a metadata restore that ended the purger, and restarted since, names the disk peering waits for in its facts.
func TestADisksFactsNameTheDiskAPGWaitsForAfterARestore(t *testing.T) {
	disk := sim.NewDisk(devBlocks)
	d := writing(newDevRun(t, disk))
	for i := range uint64(2) {
		d.answer(chunkstore.SessionTable{Version: 3 + i, Next: 6, Live: []uint64{5}, Purgers: 1 + i})
		d.take()
		d.settle()
		if i > 0 {
			continue
		}
		if !d.write(1) {
			t.Fatal("the write was not acknowledged")
		}
		u := chunkstore.Update{Kind: chunkstore.KindPunch, ID: 2, PG: chunkstore.PGFields{Epoch: 2, PG: core.PGID{Pool: 1}, Interval: 1}, Session: chunkstore.PurgerSession(1), Shard: 1, Term: 1,
			Incarnation: 1, Chunk: core.ChunkID{Volume: 1, Inode: 7}, Len: core.ChunkSize, Oldest: 2}
		ev := core.Event{Kind: core.EvNetRecv, Peer: client}
		ev.Msg.Len = uint16(len(chunkstore.AppendUpdate(ev.Msg.Body[:0], &u)))
		d.onEvent(&ev)
		d.take()
		d.settle()
		if rps := d.replies(); len(rps) != 1 || rps[0].Status != chunkstore.StatusOK {
			t.Fatalf("the punch is answered %+v", rps)
		}
	}
	d = writing(newDevRun(t, disk))
	d.answer(chunkstore.SessionTable{Version: 4, Next: 6, Live: []uint64{5}, Purgers: 2})
	d.take()
	d.settle()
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
