package meta

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// sessBeat sends voter i the next heartbeat of c's session and returns its answer, 0 for none.
func (r *hostRun) sessBeat(i int, c *sessClient) SessionStatus {
	r.t.Helper()
	clear := func() {
		for _, a := range r.sent {
			free(&core.Context{Pool: r.pool}, &a.Msg)
		}
		r.sent = r.sent[:0]
	}
	clear()
	c.req++
	var m core.Msg
	b := SessionBeat{Session: c.id, Incarnation: 1, Request: c.req, Sent: r.now, Answered: c.answered, Arrived: c.arrived}
	if err := EncodeSessionBeat(r.pool, hostGroup, &b, &m); err != nil {
		r.t.Fatal(err)
	}
	r.recvAt(i, core.NodeID{Node: 9, Loop: 2}, m)
	r.dropDisks()
	defer clear()
	for j := range r.sent {
		var a SessionAnswer
		if _, kind, _, _ := Peek(&r.sent[j].Msg); kind == KindRenewed {
			if _, err := DecodeRenewed(r.pool, &r.sent[j].Msg, &a); err != nil {
				r.t.Fatal(err)
			}
			r.sent = append(r.sent[:j], r.sent[j+1:]...)
			c.answered, c.arrived = a.Request, r.now
			return a.Status
		}
	}
	return 0
}

// A leader dies with a session's fence proposed. If the fence reached the next leader's log it commits
// there, and that leader, whose first commit takes 2 s, never answers the session renewed; if not, it
// renews the session and goes on to.
func TestANewLeaderKnowsTheFenceTheLastOneProposed(t *testing.T) {
	for _, reached := range []bool{false, true} {
		r := newHostGroup(t, 3)
		r.leasing = true
		l := r.leading()
		r.run(sec)
		ctl := r.hs[l].Control()
		if ctl == nil || !ctl.StartSession(2, 1) {
			t.Fatal("the leader takes no session")
		}
		r.run(sec)
		c := &sessClient{id: 1}
		for range 3 {
			if st := r.sessBeat(l, c); st != SessionRenewed {
				t.Fatalf("answered %d before its silence", st)
			}
			r.run(sec)
		}
		r.pass = func(w *hostWork) bool {
			return !ctl.fencing(c.id) || reached && w.from == l && w.at == (l+1)%3
		}
		for end := r.now + 2*DeadWait; !ctl.fencing(c.id) && r.now < end; {
			r.run(raftshard.TickInterval)
		}
		r.run(sec / 10)
		if st := r.sessBeat(l, c); !ctl.fencing(c.id) || st != 0 {
			t.Fatalf("fence in flight %v, and the heartbeat answered %d", ctl.fencing(c.id), st)
		}
		r.down[l] = true
		led := core.Tick(0)
		r.pass = func(w *hostWork) bool {
			if led == 0 && r.hs[w.at].Shard().Raft().Leader() == uint64(w.at)+1 && w.at != l {
				led = r.now
			}
			m, ok := r.raftOf(w)
			return !ok || m.Type != raftpb.MsgAppResp || led != 0 && r.now >= led+2*sec
		}
		want, answers := SessionRenewed, 0
		if reached {
			want = SessionFenced
		}
		for end := r.now + 3*DeadWait; r.now < end; r.run(sec / 10) {
			for i, h := range r.hs {
				if i == l || h.Control() == nil {
					continue
				}
				switch st := r.sessBeat(i, c); st {
				case want:
					answers++
				case 0:
				default:
					t.Fatalf("fence reached the next leader %v: it answered %d, want %d", reached, st, want)
				}
			}
		}
		if answers == 0 {
			t.Fatalf("fence reached the next leader %v: no answer", reached)
		}
	}
}

// The fence commits, but its answer comes back as an error: the leader reads the table again, and the
// session's next heartbeat is answered fenced.
func TestAFenceWhoseAnswerIsLostIsKnownCommitted(t *testing.T) {
	r, c, _ := fenceProposed(t)
	if !r.propose(r.leasedStep()) {
		t.Fatal("no fence proposed")
	}
	if st := r.beatOf(c); st != 0 {
		t.Fatalf("answered %d while the fence was in flight", st)
	}
	r.lose = true
	r.answer()
	if st := r.beatOf(c); st != SessionFenced {
		t.Fatalf("answered %d after the lost answer", st)
	}
}
