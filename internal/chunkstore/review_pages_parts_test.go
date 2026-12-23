package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Over a link that loses messages either way, each PG's list, its images and their parts reach the member whole and once
// more only when asked for, with never more parts under way than the window; a lost last acknowledgment ends too.
func TestReviewListsInPartsCrossALossyLink(t *testing.T) {
	const pgs = 6
	resent, images := 0, 0
	for seed := range uint64(300) {
		rnd := core.NewRand(seed + 1)
		sizes := peerSizes{page: 2, part: 3, window: 2, pgs: 1}
		tbl := rtable(8, 2)
		p := &Replica{cfg: ReplicaConfig{Disk: 1}, pager: pager{peerSizes: sizes}}
		m := &Replica{cfg: ReplicaConfig{Disk: 2}, table: tbl, run: 7, pager: pager{peerSizes: sizes}}
		p.SetAddr(2, ReplicaLoop(1))
		want := map[core.PGID][2][]ChunkVersion{}
		for i := range uint32(pgs) {
			pg := core.PGID{Pool: testPool, Index: i}
			tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}}
			list := func(n uint64, base uint64) (out []ChunkVersion) {
				for k := range rnd.Below(n) {
					out = append(out, ChunkVersion{Chunk: core.ChunkID{Volume: 1, Inode: core.InodeID(base + k + 1)}, Version: MakeVersion(1, 1)})
				}
				return out
			}
			rp := peerReply{disk: 2, run: 7, list: list(12, 0), imaged: list(12, 100)}
			if len(rp.imaged) > len(rp.list) {
				images++
			}
			want[pg] = [2][]ChunkVersion{rp.list, rp.imaged}
			p.leads = append(p.leads, lead{pg: pg, interval: 1, peer: &peering{id: core.RequestID(i + 1), decided: true, acked: []uint32{1}, replies: []peerReply{rp}}})
		}
		p.table = tbl
		persisted := map[core.PGID]int{}
		now, pool := core.Tick(1), &core.Context{}
		deliver := func(b []byte, q *Peering) {
			if err := DecodePeering(b, 0, q); err != nil {
				t.Fatal(err)
			}
		}
		for round := 0; ; round++ {
			if round == 400 {
				t.Fatalf("seed %d: lists still under way, persisted %v", seed, persisted)
			}
			var out ReplicaOutput
			p.peerSend(&core.Context{Now: now}, &out)
			under := 0
			for i := range p.leads {
				if p.leads[i].peer.replies[0].out {
					under++
				}
			}
			if under > sizes.window {
				t.Fatalf("seed %d: %d parts under way, window %d", seed, under, sizes.window)
			}
			for i := range out.Actions {
				if out.Actions[i].Kind != core.ActNetSend || rnd.Below(4) == 0 {
					continue
				}
				var q Peering
				deliver(out.Actions[i].Msg.Inline(), &q)
				var back ReplicaOutput
				pg := q.PG.PG
				missing, imaged, whole := m.takePart(pool, core.NodeID{Node: 1}, &q, &back)
				ack := &Peering{Kind: KindPersistAck, ID: q.ID, PG: q.PG, Disk: 2, Decided: 1}
				if whole {
					persisted[pg]++
					if !slices.Equal(missing, want[pg][0]) || !slices.Equal(imaged, want[pg][1]) {
						t.Fatalf("seed %d, PG %d: persists list %v, images %v; want %v and %v", seed, pg.Index, missing, imaged, want[pg][0], want[pg][1])
					}
				} else {
					ack = &Peering{}
					deliver(back.Actions[0].Msg.Inline(), ack)
				}
				if rnd.Below(4) != 0 {
					p.persistAck(ReplicaLoop(1), ack, &ReplicaOutput{})
				}
			}
			done := 0
			for i := range p.leads {
				if slices.Contains(p.leads[i].peer.acked, 2) {
					done++
				}
			}
			if done == pgs {
				break
			}
			now += RetryAfter / 2
		}
		for _, n := range persisted {
			resent += n - 1
		}
	}
	t.Logf("300 seeds of %d lists: %d persisted again after a lost last acknowledgment, %d with more images than chunks listed", pgs, resent, images)
}
