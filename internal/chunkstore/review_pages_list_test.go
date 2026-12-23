package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A list the member logs in the interval between two pages of it changes what the member says: its number must say so, or a
// primary that peers in the interval again (models/peerpages' PrimaryRestart) puts together an answer the member never gave.
func TestReviewAListLoggedBetweenTwoPagesNumbersTheAnswerAnew(t *testing.T) {
	c := newRCluster(t, rtable(1, 2))
	c.inv.Off(invWholePages)
	for i := range uint32(4) {
		c.until(c.write(pg0, chunkIn(pg0, 1, i), 0, []byte{1}))
	}
	c.settle()
	c.drop = func(_ int, a *core.Action) bool {
		if a.Kind != core.ActNetSend || a.Msg.Len < headSize {
			return false
		}
		k := Kind(a.Msg.Body[1])
		return k == KindPeer || k == KindPersist
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	c.runFor(10_000)
	const member = 1
	primary := c.loops[0]
	var got []Peering
	send := func(p Peering) {
		c.call(member, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			p.PG = PGFields{Epoch: r.table.Epoch, PG: pg0, Interval: 2}
			p.Disk = member + 1
			if p.Kind == KindPersist {
				p.Run = r.run
			}
			ev := core.Event{Kind: core.EvNetRecv, Peer: primary}
			b := AppendPeering(nil, &p)
			if err := Attach(ctx.Pool, &ev.Msg, b, core.NoBuf); err != nil {
				t.Fatal(err)
			}
			r.OnEvent(ctx, &ev, out)
			for i := range out.Actions {
				a := &out.Actions[i]
				if a.Kind == core.ActNetSend && Kind(a.Msg.Body[1]) == KindPeerReply {
					frame, data := Frame(ctx.Pool, &a.Msg)
					var q Peering
					if err := DecodePeering(frame, data, &q); err != nil {
						t.Fatal(err)
					}
					q.Chunks, q.Images = slices.Clone(q.Chunks), slices.Clone(q.Images)
					got = append(got, q)
				}
			}
		})
	}
	whole := func() string {
		r := c.reps[member]
		cs, d, err := r.st.PeerState(testPool, 0, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		return reviewSay(cs, d)
	}
	before := whole()
	send(Peering{Kind: KindPeer, ID: 900})
	c.runFor(5000)
	first := got[len(got)-1]
	if first.Last || len(first.Chunks) != 2 {
		t.Fatalf("first page %+v", first)
	}
	var all []ChunkVersion
	for i := range uint32(4) {
		all = append(all, ChunkVersion{Chunk: chunkIn(pg0, 1, i), Version: MakeVersion(1, 1)})
	}
	send(Peering{Kind: KindPersist, ID: 800, Missing: all, Last: true})
	c.runFor(50_000)
	after := whole()
	if after == before {
		t.Fatal("the list changed nothing")
	}
	send(Peering{Kind: KindPeer, ID: 900, Page: 1, After: first.Chunks[1].Chunk})
	c.runFor(5000)
	second := got[len(got)-1]
	if second.Page != 1 || !second.Last {
		t.Fatalf("second page %+v", second)
	}
	mix := reviewSay(append(slices.Clone(first.Chunks), second.Chunks...), second.Decided)
	if first.Run == second.Run && first.Answer == second.Answer && mix != before && mix != after {
		t.Errorf("both pages carry run %x, answer %d:\n put together %s\n before       %s\n after        %s", first.Run, first.Answer, mix, before, after)
	}
}
