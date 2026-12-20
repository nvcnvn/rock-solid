package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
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
