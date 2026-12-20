package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A node leaves a silent voter on the faster of its clocks, so a time daemon slowing its boot clock
// cannot hold it past the grace a new leader counts on the slower of its own.
func TestANodeLeavesASilentVoterOnItsFasterClock(t *testing.T) {
	r := three(t)
	r.served(3)
	from, raw := r.ctx.Now, r.ctx.Raw
	r.out.Reset()
	for !r.out.Moved && r.ctx.Now-from <= meta.MoveAfter+Interval {
		r.ctx.Now += Interval
		r.ctx.Raw += Interval * 5 / 4
		r.beat()
	}
	if !r.out.Moved || r.ctx.Raw-raw <= meta.MoveAfter || r.ctx.Now-from > meta.MoveAfter {
		t.Fatalf("moved %v after %d µs on the boot clock, %d on the raw one", r.out.Moved, r.ctx.Now-from, r.ctx.Raw-raw)
	}
}

// A move sends the voter it moves to the node's heartbeat at once: a redirect's answer comes just
// after the heartbeat it answers, so waiting for HeartbeatTimer leaves the node's disks an Interval
// longer without the membership they start on (#240).
func TestAMoveToANamedLeaderSendsItTheHeartbeatAtOnce(t *testing.T) {
	r := three(t)
	r.from(ctl, leader(other, true))
	if !r.out.Moved {
		t.Fatal("did not move to the leader its voter named")
	}
	reports := 0
	for _, a := range r.out.Actions {
		if _, k, _, _ := meta.Peek(&a.Msg); a.Kind == core.ActNetSend && k == meta.KindNodeReport && a.Peer == other {
			reports++
		}
		free(&r.ctx, &a.Msg)
	}
	if reports != 1 {
		t.Fatalf("a move to %v sent it %d heartbeats", other, reports)
	}
}

// A node's facts give the memberships its voters sent, the last one's age and how long until it moves to the next
// voter, on the faster clock, if none comes, and never with one voter: a fenced voter answers nothing, and audit240 needed a debug hook to see a
// node wait out MoveAfter in front of one (#240).
func TestANodesFactsSayWhenItMovesToTheNextVoter(t *testing.T) {
	r := three(t)
	r.ctx.Now += 2 * Interval
	r.ctx.Raw += 3 * Interval
	var f ops.Facts
	r.n.Facts(&r.ctx, &f)
	if m := f.Map; m.ReportsTo != ctl.Node || m.Memberships != 1 || m.MembershipAgeUs != 2*Interval || m.MovesInUs != meta.MoveAfter-3*Interval {
		t.Fatalf("map facts %+v", m)
	}
	r.n.cfg.Ctls = r.n.cfg.Ctls[:1]
	r.n.Facts(&r.ctx, &f)
	if f.Map.MovesInUs != 0 {
		t.Fatalf("a node with one voter moves to another in %d µs", f.Map.MovesInUs)
	}
}
