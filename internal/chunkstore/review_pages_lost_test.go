package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A primary restarts and peers in the interval it led before, as its first table was an older one: only that first table has
// it ask for a new interval. Its earlier run's list, still in a member's socket, lands there once the member answered the
// first page, and the last page says that the member persisted the interval's decision. Put together, the member vouches for
// the older version it holds, and the acknowledged write is dropped.
func TestReviewAnAckedWriteSurvivesAListThatLandsBetweenTwoPages(t *testing.T) {
	c := newRCluster(t, rtable(1, 2))
	c.inv.Off(invWholePages)
	var chs []core.ChunkID
	for i := range uint32(4) {
		chs = append(chs, chunkIn(pg0, 1, i))
	}
	slices.SortFunc(chs, func(a, b core.ChunkID) int {
		if a.Hash() < b.Hash() {
			return -1
		}
		return 1
	})
	for _, ch := range chs {
		c.until(c.write(pg0, ch, 0, []byte{1}))
	}
	ch := chs[0]
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.until(c.write(pg0, ch, 0, []byte{2}))
	c.settle()
	v := c.newest(0, ch)
	before := c.table

	var list []byte
	landed, crashed := false, false
	frameOf := func(d int, a *core.Action) []byte {
		b := slices.Clone(a.Msg.Inline())
		if a.Msg.Buf != core.NoBuf {
			b = append(b, c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf)...)
		}
		return b
	}
	kindOf := func(d int, a *core.Action) Kind {
		if a.Kind != core.ActNetSend {
			return 0
		}
		if b := frameOf(d, a); len(b) >= headSize {
			return Kind(b[1])
		}
		return 0
	}
	pagesOfB := 0
	c.drop = func(d int, a *core.Action) bool {
		if d == 0 && !crashed && kindOf(d, a) == KindPersist {
			if a.Peer == c.loops[1] {
				list = frameOf(d, a)
			}
			return true
		}
		if d == 1 && crashed && kindOf(d, a) == KindPeerReply {
			pagesOfB++
		}
		return false
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), false)
	now := c.table
	for i := 0; list == nil; i++ {
		if i == 1_000_000 || !c.step() {
			t.Fatal("no list for disk 2")
		}
	}
	crashed = true
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.table = before
	c.s.Restart(0)
	c.table = now
	for i := 0; !c.reps[0].st.Serving() || c.reps[0].table.Epoch == 0; i++ {
		if i == 1_000_000 || !c.step() {
			t.Fatal("disk 1 does not serve")
		}
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, now, out) })
	for i := 0; !c.pgActive(&c.table.Pools[0], 0); i++ {
		if i == 2_000_000 || !c.step() {
			t.Fatalf("PG not active: %+v", c.reps[0].leads)
		}
		if pagesOfB >= 1 && !landed {
			landed = true
			c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
				ev := core.Event{Kind: core.EvNetRecv, Peer: c.loops[0]}
				if err := Attach(ctx.Pool, &ev.Msg, list, core.NoBuf); err != nil {
					t.Fatal(err)
				}
				r.OnEvent(ctx, &ev, out)
			})
		}
	}
	if !landed {
		t.Fatal("the list never landed")
	}
	c.runFor(3_000_000)
	c.settle()
	got := c.readNow(pg0, ch, 0, 1)
	t.Logf("%d pages of disk 2; disks 1, 2, 3 hold %#x %#x %#x, acknowledged %#x", pagesOfB, c.newest(0, ch), c.newest(1, ch), c.newest(2, ch), v)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("the acknowledged write %#x of 2 is gone: a read gives %v", v, got)
	}
}
