package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1 ordered the punch, heard of the restore and restarted, disk 2 logged the punch, and disk 3, which lacks it, is away. Disk 2 leads, has answered its own
// peering and waits for disk 1's answer as it hears of the restore: what it answered says nothing of the doubt, so it answers again, and the group waits for
// disk 3. The chunk keeps its bytes. Planted, the old answer counts and the chunk is freed.
func TestAPrimaryThatHearsOfARestoreWhilePeeringAnswersItselfAgain(t *testing.T) {
	t.Parallel()
	now := SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}
	for _, planted := range []bool{false, true} {
		c, ch, _ := orderedBefore(t, 3, 1, PurgerSession(3), SessionTable{}, false, nil)
		c.setSessions(now, 0)
		c.runFor(100_000)
		if c.s.CrashRandom(0); !c.s.Node(0).Up() {
			c.s.Restart(0)
		}
		c.runFor(1_000_000)
		c.reps[1].plant.standsSilent = planted
		next := c.next(func(t *Table) { ledBy(2)(t); mark(t, pg0, 3, MarkDown) })
		c.noteTable(&next)
		c.drop = func(d int, a *core.Action) bool { return d == 0 && a.Peer == c.loops[1] }
		c.hand(next, 0, 1)
		c.runFor(5_000_000)
		_, e := c.table.entry(pg0)
		if l := c.reps[1].leadIn(pg0, e.Interval); l == nil || l.peer == nil || len(l.peer.replies) != 1 {
			t.Fatalf("the primary has not answered itself alone: %+v", l)
		}
		c.setSessions(now, 0, 1)
		c.runFor(1_000_000)
		c.drop = nil
		c.runFor(5_000_000)
		if c.active() != planted {
			t.Errorf("planted %v: the group serves before disk 3 answered: %v", planted, c.active())
		}
		c.back(2)
		c.handUp(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1); mark(t, pg0, 3, MarkUp) })
		for d := range 3 {
			if got := c.diskBlock(d, ch, 0); (got[0] == 0x11) == planted {
				t.Errorf("planted %v: disk %d holds %#x", planted, d+1, got[0])
			}
		}
	}
}

// A primary has every answer and waits for its turn to decide, as another group took this one's, when it hears of the restore. Its own answer no longer
// counts, so it must not decide, and it asks itself again at once, not after the wait for an unanswered ask.
func TestAPrimaryThatHearsOfARestoreAboutToDecideAnswersItselfFirst(t *testing.T) {
	t.Parallel()
	c := clusterOf(t, 2, 1)
	c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
	c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1)
	next := c.next(func(t *Table) { setInterval(t, pg0, 3) })
	c.noteTable(&next)
	c.drop = func(d int, a *core.Action) bool { return a.Peer == c.loops[0] }
	c.hand(next, 0, 1)
	c.runFor(5_000_000)
	l := c.reps[0].leadIn(pg0, 3)
	if l == nil || l.peer == nil || l.peer.decided || len(l.peer.replies) != 1 {
		t.Fatalf("the primary does not wait for the member alone: %+v", l)
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.pager.stepAt = ctx.Now
		r.peerReply(r.lead(pg0), peerReply{disk: 2, decided: 2}, out)
		if !l.peer.heard {
			t.Error("the primary has not every answer")
		}
		r.SetSessions(ctx, SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, 0, out)
	})
	if l.peer.decided || l.peer.heard {
		t.Error("the group decides without the primary's answer")
	}
	c.runFor(RetryAfter / 10)
	if !l.peer.decided {
		t.Error("the primary has not answered itself again")
	}
}
