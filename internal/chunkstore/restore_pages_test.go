package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A machine that stood still through a metadata restore wakes while its placement group peers without the other copy's node. The primary has
// the first page of its own disk's answer when the table comes that ends the purger whose punch it ordered. Wherever the punched chunk
// is in the answer, it keeps its bytes and is served, also past a restart: the punch is dropped though the table came late, and the answer, part of which may have
// named the punch, starts again.
func TestAPunchEndedBetweenTwoPagesOfAnAnswerFreesNothing(t *testing.T) {
	var chunks []core.ChunkID
	for i := range core.InodeID(6) {
		chunks = append(chunks, core.ChunkID{Volume: 1, Inode: i + 1})
	}
	slices.SortFunc(chunks, compareKeys)
	for _, tc := range []struct {
		name    string
		punched int
	}{{"in the page given", 0}, {"in a page to come", len(chunks) - 1}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := punchedAway(t, 2, 1, PurgerSession(3), chunks, tc.punched, false, nil)
			next := c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) })
			c.noteTable(&next)
			c.hand(next, 0)
			r := c.reps[0]
			for mid, end := false, c.s.Time()+10_000_000; !mid; {
				if !c.step() || c.s.Time() > end {
					t.Fatal("the group peered with no pass between two pages of its primary's answer")
				}
				if l := r.lead(pg0); l >= 0 && r.leads[l].peer != nil {
					mid = slices.ContainsFunc(r.leads[l].peer.gathers, func(g gather) bool { return g.disk == 1 && g.page > 0 })
				}
			}
			c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0)
			c.untilActive()
			if i, ok := r.endedOf(pg0); !ok || r.pager.ended[i].takenBack {
				t.Error("the disk holds that it took back a whole answer, where it gave none before it dropped the punch")
			}
			check := func(when string) {
				t.Helper()
				for i, ch := range chunks {
					if got := c.readNow(pg0, ch, 0, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, 0x11)) {
						t.Errorf("%s chunk %d of the answer, with chunk %d punched, reads %x", when, i, tc.punched, got[:min(4, len(got))])
					}
				}
			}
			check("peered,")
			c.s.CrashRandom(0)
			if !c.s.Node(0).Up() {
				c.s.Restart(0)
			}
			c.runFor(1_000_000)
			c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
			check("restarted,")
		})
	}
}

// A machine that stood still through a metadata restore ordered a punch, and its disk answers the peering of the group's next primary with it. It hears that
// the restore ended the purger, and only then comes a copy of the primary's first ask, sent as the answer was slow, and then the list decided from that
// answer. The disk has dropped the punch, and refuses the list: no group serves with a copy that counts as whole and is not. Planted,
// the disk takes the list and the two copies differ.
func TestAListMadeFromAnAnswerTakenBackIsRefused(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		ch := chunkIn(pg0, 1, 0)
		c, _ := punchedAway(t, 3, 2, PurgerSession(3), []core.ChunkID{ch}, 0, false, nil)
		c.reps[0].plant.listTakenBack = planted
		h := c.holdLists(0)
		next := c.next(func(t *Table) { ledBy(2)(t); mark(t, pg0, 3, MarkDown) })
		c.noteTable(&next)
		c.hand(next, 0, 1)
		c.untilHeld(h, pg0)
		c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0, 1)
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			arrives(t, ctx, r, c.loops[1], h.asks[pg0], out)
		})
		c.runFor(10_000)
		c.drop = nil
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			arrives(t, ctx, r, c.loops[1], h.lists[pg0], out)
		})
		c.runFor(3_000_000)
		if !c.active() {
			c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) })
			c.runFor(3_000_000)
		}
		read := c.readNow(pg0, ch, 0, core.BlockSize)
		if got := c.diskBlock(0, ch, 0); bytes.Equal(got, read) == planted {
			t.Errorf("planted %v: the group serves, disk 1 holds %x, and the chunk reads %x", planted, got[:4], read[:4])
		}
	}
}
