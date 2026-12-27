package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A primary keeps its lead into the next interval while its punch of a whole chunk waits for disk 2's acknowledgment, which comes behind the
// page of its own answer that names the chunk: with blocks, as the punch is not mapped. The number stays, so the primary decides from that. It
// is what a whole answer in one page says when the acknowledgment comes behind it, and costs no write; disk 3, which lacks the punch, gets it at once with
// room for a chunk, and without on the next write of the chunk or at the next peering, never waiting for good.
func TestAPunchAcknowledgedBehindItsPageCostsNoWrite(t *testing.T) {
	t.Parallel()
	a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	for i := uint32(2); compareKeys(a, b) > 0; i++ {
		b = chunkIn(pg0, 1, i)
	}
	for _, tc := range []struct {
		name string
		room uint64
		free func(c *rcluster)
	}{
		{"disk 3 has room", 1000 * core.BlocksPerChunk, nil},
		{"none, then a write of the chunk", core.BlocksPerChunk / 2, func(c *rcluster) { c.until(c.write(pg0, a, 5*core.BlockSize, []byte{7})) }},
		{"none, then the next peering", core.BlocksPerChunk / 2, func(c *rcluster) {
			c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), true)
		}},
	} {
		for _, page := range []int{1, 800} {
			c := newRCluster(t, rtable(1, 1))
			for _, r := range c.reps {
				r.pager.page = page
			}
			c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { r.SetDisk(3, tc.room, 0) })
			for _, ch := range []core.ChunkID{a, b} {
				c.until(c.write(pg0, ch, 0, []byte{1}))
			}
			c.settle()
			c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
			c.settle()
			var ack sent
			c.drop = func(d int, act *core.Action) bool {
				m := c.sentBy(d, act)
				if d == 1 && m.kind() == KindAck {
					ack = m
				}
				return d == 1 && (m.kind() == KindAck || m.kind() == KindPeerReply)
			}
			punch := c.update(c.pgFields(pg0), a, 0, nil, core.ChunkSize, nil)
			for i := 0; ack.kind() == 0 || c.reps[0].Store().Newest(testPool, a) == 0; i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatal("disk 2 acknowledged no punch")
				}
			}
			c.runFor(20_000)
			c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown); mark(t, pg0, 3, MarkUp) }), false)
			var first []ChunkPeer
			for i := 0; first == nil; i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatal("disk 1 gave no page of its answer")
				}
				pr := c.reps[0].leads[0].peer
				if pr == nil {
					continue
				}
				if j := slices.IndexFunc(pr.gathers, func(g gather) bool { return g.disk == 1 && g.page == 1 }); j >= 0 {
					first = slices.Clone(pr.gathers[j].chunks)
				} else if j := slices.IndexFunc(pr.replies, func(rp peerReply) bool { return rp.disk == 1 }); j >= 0 {
					first = slices.Clone(pr.replies[j].chunks)
				}
			}
			if len(first) != min(page, 2) || first[0].Chunk != a || first[0].Empty {
				t.Fatalf("%s, %d a page: disk 1's answer so far is %+v, want chunk a with blocks", tc.name, page, first)
			}
			c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
				was := r.answerOf(pg0)
				arrives(t, ctx, r, c.loops[1], ack, out)
				now, _, _, err := r.st.PeerPage(testPool, 0, 1, nil, 1, nil)
				first[0].Empty = true
				if err != nil || now[0] != first[0] || r.answerOf(pg0) != was {
					t.Fatalf("%s, %d a page: behind the acknowledgment disk 1 says %+v (%v) under number %d, want %+v under %d", tc.name, page, now, err, r.answerOf(pg0), first[0], was)
				}
			})
			c.untilActive()
			c.settle()
			if rp := c.reply(punch); rp.Status != StatusOK {
				t.Errorf("%s, %d a page: the punch is answered %+v", tc.name, page, rp)
			}
			if tc.free != nil {
				if x := c.listed(2, a); x.ListedIn == 0 {
					t.Fatalf("%s, %d a page: disk 3 holds chunk a as %+v before it has room, so the case tests nothing", tc.name, page, x)
				}
				tc.free(c)
				c.settle()
			}
			want, _ := c.reps[0].Store().Index().Chunk(testPool, a)
			if x := c.listed(2, a); x.ListedIn != 0 || x.Whole != want.Version || x.Version != want.Version {
				t.Errorf("%s, %d a page: disk 3 holds chunk a as %+v, disk 1 as %+v", tc.name, page, x, want)
			}
			for d, r := range c.reps {
				if e, _ := r.Store().Index().Lookup(testPool, a, 0); e.LBA != 0 {
					t.Errorf("%s, %d a page: disk %d still holds the block punched", tc.name, page, d+1)
				}
			}
			if got := c.readNow(pg0, b, 0, 1); got[0] != 1 {
				t.Errorf("%s, %d a page: chunk b reads %x", tc.name, page, got)
			}
		}
	}
}
