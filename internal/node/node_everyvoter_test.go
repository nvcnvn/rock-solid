package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A heartbeat's report goes to every voter, so whichever leads next knows when the node last spoke; what else it sends goes
// to the voter it follows.
func TestAHeartbeatReportsToEveryVoter(t *testing.T) {
	r := three(t)
	r.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
	var to []core.NodeID
	for _, a := range r.out.Actions {
		if a.Kind != core.ActNetSend {
			continue
		}
		if _, k, _, _ := meta.Peek(&a.Msg); k == meta.KindNodeReport {
			to = append(to, a.Peer)
		} else if a.Peer != ctl {
			t.Errorf("a message of kind %d went to %v", k, a.Peer)
		}
		free(&r.ctx, &a.Msg)
	}
	if want := []core.NodeID{ctl, other, {Node: 7}}; !slices.Equal(to, want) {
		t.Fatalf("reported to %v, want %v", to, want)
	}
}

// A node whose voter died with its connections open follows the voter that answers its report with a membership, which only
// a leader under its lease does, at once rather than once its own voter was silent for MoveAfter.
func TestANodeFollowsTheVoterThatAnswersUnderALease(t *testing.T) {
	r := three(t)
	r.served(3)
	r.ctx.Now += 4 * Interval
	r.from(core.NodeID{Node: 7}, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{}, m)
	})
	if !r.out.Moved || r.out.Ctl != (core.NodeID{Node: 7}) || r.n.Ctl() != r.out.Ctl {
		t.Fatalf("moved %v to %v, following %v", r.out.Moved, r.out.Ctl, r.n.Ctl())
	}
	r.served(3)
}

// A client, which has no disk a new leader could mark, reports to its own voter only, and to every voter once that one has
// not answered for two heartbeats, as a dead machine's does not, so the voter that leads next takes it over at once.
func TestAClientReportsToEveryVoterOnlyWhileItsOwnIsSilent(t *testing.T) {
	r := three(t)
	r.n.cfg.Client = true
	r.served(3)
	beat := func() (to []core.NodeID) {
		r.out = Output{}
		r.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
		for _, a := range r.out.Actions {
			if a.Kind == core.ActNetSend {
				if _, k, _, _ := meta.Peek(&a.Msg); k == meta.KindNodeReport {
					to = append(to, a.Peer)
				}
				free(&r.ctx, &a.Msg)
			}
		}
		return to
	}
	if got := beat(); !slices.Equal(got, []core.NodeID{ctl}) {
		t.Errorf("answered, it reports to %v", got)
	}
	r.ctx.Now += 2 * Interval
	r.ctx.Raw += 2 * Interval
	if got, want := beat(), []core.NodeID{ctl, other, {Node: 7}}; !slices.Equal(got, want) {
		t.Errorf("not answered for 2 s, it reports to %v, want %v", got, want)
	}
}
