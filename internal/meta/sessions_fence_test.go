package meta

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// fenceProposed is a leader that renewed two sessions, then heard nothing of the first, quiet, until its
// lease ran out, while it renewed busy every second; its next step is due to propose the fence of quiet.
func fenceProposed(t *testing.T) (r *ctlRun, quiet, busy *sessClient) {
	t.Helper()
	r = newCtlRun(t)
	cs := r.startSessions(2)
	quiet, busy = cs[0], cs[1]
	for range 2 {
		r.tick(sec)
		r.renew(quiet, r.now)
		r.renew(busy, r.now)
	}
	for last := r.now; r.now+sec < last+SessionLease; {
		r.tick(sec)
		r.renew(busy, r.now)
		r.sessStep()
	}
	r.tick(sec)
	r.renew(busy, r.now)
	return r, quiet, busy
}

func (r *ctlRun) leasedStep() *ControlInputs {
	return &ControlInputs{Now: r.now, Raw: r.raw, Leased: true}
}

// beatOf sends c's heartbeat now and returns its answer, 0 when the leader leaves it unanswered.
func (r *ctlRun) beatOf(c *sessClient) SessionStatus {
	c.req++
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Request: c.req, Sent: r.now, Answered: c.answered, Arrived: c.arrived}, &a) {
		return 0
	}
	c.answered, c.arrived = a.Request, r.now
	return a.Status
}

func renewalDuringFence(t *testing.T, pl sessionPlants) error {
	r, c, _ := fenceProposed(t)
	r.ctl.plant = pl
	if !r.propose(r.leasedStep()) {
		t.Fatal("the leader proposed no fence once the lease ran out")
	}
	r.tick(sec / 10)
	renewed := r.beatOf(c) == SessionRenewed
	r.answer()
	r.c.agree()
	if !r.fenced(c.id) {
		t.Fatal("the proposed fence did not commit")
	}
	if st := r.beatOf(c); st != SessionFenced {
		t.Fatalf("the heartbeat sent again after the fence is answered %d", st)
	}
	if renewed {
		return fmt.Errorf("%s: session %d was answered renewed while its fence was in flight", invSessionLease, c.id)
	}
	return nil
}

// A session sends no heartbeat while its lease runs out on the leader, which proposes a Txn fencing it.
// A heartbeat that arrives before the Txn commits is not answered renewed; sent again after, it is
// answered fenced.
func TestARenewalAnsweredWhileAFenceIsInFlightKeepsTheSessionLive(t *testing.T) {
	if err := renewalDuringFence(t, sessionPlants{}); err != nil {
		t.Error(err)
	}
	if err := renewalDuringFence(t, sessionPlants{pendingRenews: true}); err == nil {
		t.Error("a renewal answered during the fence broke nothing")
	}
}

// The leader's Txn fencing a session never commits. If the session sent a heartbeat meanwhile, which got
// no answer, the next Txn does not fence it, and its next heartbeat renews it; if not, the next one does.
func TestASessionHeardDuringAFenceThatNeverCommitsLives(t *testing.T) {
	for _, heard := range []bool{false, true} {
		r, c, _ := fenceProposed(t)
		r.proposeLost()
		if heard {
			if st := r.beatOf(c); st != 0 {
				t.Fatalf("the heartbeat during the fence is answered %d", st)
			}
		}
		r.dropped()
		r.sessStep()
		if r.fenced(c.id) == heard {
			t.Fatalf("heard %v, fenced by the next Txn %v", heard, r.fenced(c.id))
		}
		r.tick(sec)
		if st := r.beatOf(c); heard && st != SessionRenewed {
			t.Fatalf("the next heartbeat is answered %d", st)
		}
	}
}

// proposeLost has the leader propose a Txn that never reaches its group, and dropped answers it so.
func (r *ctlRun) proposeLost() {
	r.t.Helper()
	r.out.Reset()
	if err := r.ctl.Step(r.leasedStep(), 1<<40, &r.out); err != nil || !r.out.Propose {
		r.t.Fatalf("proposed %v, %v", r.out.Propose, err)
	}
	r.tick(sec / 10)
}

func (r *ctlRun) dropped() {
	r.t.Helper()
	a := Answer{Token: 1 << 40, Result: Result{FailedCheck: -1}, Err: raft.ErrProposalDropped}
	if err := r.ctl.Answer(r.c.n[r.l].s.State(), &a, &r.out); err != nil {
		r.t.Fatal(err)
	}
}

// A session being evicted, or whose daemon said goodbye, is answered during its fence, with no renewal,
// and its heartbeat does not put off the next fence when the first never commits.
func TestAHeartbeatDuringAFenceDoesNotPutOffAnEvictionOrAGoodbye(t *testing.T) {
	for _, goodbye := range []bool{false, true} {
		r, c, _ := fenceProposed(t)
		if goodbye {
			c.req++
			b := SessionBeat{Session: c.id, Incarnation: 1, Request: c.req, Sent: r.now, Issuer: r.ctl.issuer, Leaving: true}
			if !r.ctl.Renew(r.at(), true, &b, &SessionAnswer{}) {
				t.Fatal("the goodbye got no answer")
			}
		} else if err := r.ctl.Evict(c.id, 7, r.now); err != nil {
			t.Fatal(err)
		}
		r.proposeLost()
		if st := r.beatOf(c); st != SessionHeld {
			t.Fatalf("goodbye %v: answered %d, want held", goodbye, st)
		}
		r.dropped()
		r.sessStep()
		if !r.fenced(c.id) {
			t.Fatalf("goodbye %v: not fenced by the next Txn", goodbye)
		}
	}
}

// The commit of one session's fence takes three leases. Every other session is renewed at each heartbeat
// meanwhile, and none is fenced after it.
func TestASlowFenceCommitCostsNoOtherSessionItsLease(t *testing.T) {
	r, quiet, busy := fenceProposed(t)
	if !r.propose(r.leasedStep()) {
		t.Fatal("no fence proposed")
	}
	for range 3 * SessionLease / sec {
		r.tick(sec)
		if err := r.ctl.Step(r.leasedStep(), 0, &ControlOutput{}); err != nil {
			t.Fatal(err)
		}
		if q, b := r.beatOf(quiet), r.beatOf(busy); q != 0 || b != SessionRenewed {
			t.Fatalf("during the commit the session it fences is answered %d, the other %d", q, b)
		}
	}
	r.answer()
	r.sessStep()
	if !r.fenced(quiet.id) || r.fenced(busy.id) {
		t.Fatalf("fenced the quiet session %v, the busy one %v", r.fenced(quiet.id), r.fenced(busy.id))
	}
}

func slowCommitRun(t *testing.T, seed uint64, pl sessionPlants) error {
	return sessionRunCalls(t, seed, pl, clientPlants{}, invSessionLease, nil, &sim.Calls{}, nil, 3*sec)
}

// No session is fenced while its client's lease runs when each control-plane commit takes up to 3 s.
func TestNoSessionIsFencedWhileLeasedWhenCommitsAreSlow(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := slowCommitRun(t, seed, sessionPlants{}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestARenewalDuringASlowFenceBreaksTheSessionRun(t *testing.T) {
	scan(t, 74, seeds.For(1, 300), "renewed while its fence is proposed", invSessionLease, func(seed uint64) error {
		return slowCommitRun(t, seed, sessionPlants{pendingRenews: true})
	})
}
