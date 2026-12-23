package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// A successor's heartbeat naming a new incarnation of its session commits it in a new table
// version, which storage nodes get with the incarnation; the answers name it only once every node
// holds that version, and a load reads it back.
func TestANewIncarnationIsCommittedAndNamedOnceAcknowledged(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	beat := func(inc uint64) SessionAnswer {
		c.req++
		var a SessionAnswer
		if !r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Incarnation: inc, Request: c.req, Sent: r.now}, &a) || a.Status != SessionRenewed {
			t.Fatalf("answer %+v", a)
		}
		return a
	}
	if a := beat(1); a.Incarnation != 1 {
		t.Fatalf("the first incarnation answered as %d", a.Incarnation)
	}
	if a := beat(5); a.Incarnation != 0 {
		t.Fatalf("an uncommitted incarnation answered as %d", a.Incarnation)
	}
	r.sessStep()
	s := r.ctl.SessionTable()
	if s.Version != 1 || s.Sessions[0].Incarnation != 5 || s.Sessions[0].Raised != 1 || !r.out.SessionPush {
		t.Fatalf("after the commit %+v, push %v", s, r.out.SessionPush)
	}
	if st := s.Storage(); !slices.Equal(st.Incs, []uint64{5}) {
		t.Fatalf("storage nodes get incarnations %v", st.Incs)
	}
	if a := beat(5); a.Incarnation != 0 {
		t.Fatalf("an unacknowledged incarnation answered as %d", a.Incarnation)
	}
	for n := range uint32(5) {
		nr := r.reports[n]
		nr.Sessions = 1
		r.heartbeat(&nr)
	}
	r.sessStep()
	if a := beat(5); a.Incarnation != 5 || r.ctl.SessionTable().Acked != 1 {
		t.Fatalf("an acknowledged incarnation answered as %d", a.Incarnation)
	}
	if got := r.load(r.l).SessionTable(); got.Sessions[0].Incarnation != 5 || got.Sessions[0].Raised != 1 {
		t.Fatalf("read back %+v", got)
	}
}

// Planted answerOnCommit (sessions' neg-answer-on-commit), the leader names an incarnation once
// its version commits, before every storage node holds it, so the successor settles and closes
// its predecessor's files while a node still accepts the predecessor's writes.
func TestPlantedAnswerOnCommitNamesAnUnacknowledgedIncarnation(t *testing.T) {
	r := newCtlRun(t)
	r.ctl.plant.answerOnCommit = true
	c := r.startSessions(1)[0]
	var a SessionAnswer
	c.req++
	r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Incarnation: 5, Request: c.req, Sent: r.now}, &a)
	r.sessStep()
	c.req++
	r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Incarnation: 5, Request: c.req, Sent: r.now}, &a)
	if s := r.ctl.SessionTable(); a.Incarnation != 5 || s.Acked >= s.Sessions[0].Raised {
		t.Fatalf("planted: answered %d with the table %+v", a.Incarnation, s)
	}
}

// A successor's session client beats under the incarnation it resumed with, and is settled only
// by an answer naming that incarnation; a new session's first incarnation is settled from its start.
func TestAResumedSessionIsSettledByAnAnswerNamingItsIncarnation(t *testing.T) {
	g := core.NodeID{Node: 100}
	sc := NewSessionClient(ClientLease, 3, 1<<32, core.NewRand(1))
	if !sc.Settled() {
		t.Fatal("a new session waits to be settled")
	}
	sc.Resume(7, 5)
	var b SessionBeat
	if at := (lease.Time{Boot: sec, Raw: sec}); !sc.Beat(g, at, &b) || b.Session != 7 || b.Incarnation != 5 || sc.Settled() {
		t.Fatalf("resumed: beat %+v, settled %v", b, sc.Settled())
	}
	a := SessionAnswer{Request: b.Request, Raw: sec, Status: SessionRenewed}
	if sc.Answer(g, 1, &a, lease.Time{Boot: sec + 1, Raw: sec + 1}); sc.Settled() {
		t.Fatal("settled by an answer naming no incarnation")
	}
	a.Incarnation = 5
	if sc.Answer(g, 1, &a, lease.Time{Boot: sec + 2, Raw: sec + 2}); !sc.Settled() {
		t.Fatal("not settled by an answer naming its incarnation")
	}
}

// A daemon that took over a session is measured as its predecessor was, wherever the numbers of its
// heartbeats start and though one of the predecessor's arrives late: if it dies, its session is
// fenced a session_lease after its last renewal, not dead_wait (#473).
func TestASuccessorsDeathIsWaitedForNoLongerThanItsPredecessors(t *testing.T) {
	const pred = 5
	for _, tc := range []struct {
		name string
		base uint64
		late bool
	}{{"numbered above", pred + 1, false}, {"numbered below", pred - 1, false}, {"numbered below, a late heartbeat", pred - 1, true}} {
		r := newCtlRun(t)
		id := r.startSessions(1)[0].id
		dead := &byeClient{SessionClient: NewSessionClient(clientLease, 0, pred<<32, core.NewRand(1)), r: r}
		dead.id = id
		dead.renew()
		r.tick(sec)
		var late SessionBeat
		if !dead.Beat(core.NodeID{Node: 100 + uint32(r.l)}, r.at(), &late) {
			t.Fatal("no heartbeat is due")
		}
		next := &byeClient{SessionClient: NewSessionClient(clientLease, 0, tc.base<<32, core.NewRand(2)), r: r}
		next.Resume(id, 2)
		next.renew()
		if tc.late {
			var a SessionAnswer
			r.ctl.Renew(r.at(), true, &late, &a)
			next.renew()
		}
		last := r.now
		for !r.fenced(id) && r.now < last+2*DeadWait {
			r.tick(sec / 10)
			r.sessStep()
		}
		if took := r.now - last; took < SessionLease || took > SessionLease+sec/5 {
			t.Errorf("%s: fenced %.1f s after its last renewal", tc.name, float64(took)/1e6)
		}
	}
}
