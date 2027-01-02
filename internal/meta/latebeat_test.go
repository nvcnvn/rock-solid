package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A session starts and renews twice, so the leader has measured a session_lease wait. A
// heartbeat with an older request ID from the same incarnation, delayed in the network, then
// arrives 1.5 s after the last renewal, and the daemon dies without another heartbeat. The late
// older heartbeat must not reset the measured lease: the leader must fence the session a
// session_lease after the last renewal, not dead_wait after the late heartbeat.
func TestALateOlderHeartbeatDoesNotDelayTheFencePastSessionLease(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	const inc = uint64(1)
	base := uint64(5) << 32
	renew := func(req, answered uint64, sent, arrived core.Tick) SessionAnswer {
		r.t.Helper()
		var a SessionAnswer
		b := SessionBeat{Session: c.id, Incarnation: inc, Request: req, Sent: sent, Answered: answered, Arrived: arrived}
		if !r.ctl.Renew(r.at(), true, &b, &a) || a.Status != SessionRenewed {
			t.Fatalf("heartbeat %d was not renewed: %+v", req, a)
		}
		return a
	}
	r.tick(sec)
	r.sessStep()
	first := base | 1
	renew(first, 0, r.now, 0)
	r.tick(sec)
	second := base | 2
	renew(second, first, r.now, r.now-sec)
	last := r.now
	r.sessStep()
	r.tick(sec + sec/2)
	var a SessionAnswer
	late := SessionBeat{Session: c.id, Incarnation: inc, Request: first, Sent: last - sec, Answered: 0}
	if !r.ctl.Renew(r.at(), true, &late, &a) || a.Status == SessionRenewed {
		t.Fatalf("the late older heartbeat was answered %+v, want an answer that gives no lease", a)
	}
	for !r.fenced(c.id) && r.now < last+DeadWait+4*sec {
		r.tick(sec / 10)
		r.sessStep()
	}
	if took := r.now - last; took < SessionLease || took > SessionLease+sec/5 {
		t.Fatalf("session %d fenced %.1f s after its last renewal, want %.1f s, not dead_wait after the late older heartbeat",
			c.id, float64(took)/1e6, float64(SessionLease)/1e6)
	}
}

// A daemon renews twice, so the leader has measured a session_lease wait, and then
// dies. A network duplicate of its last heartbeat arrives two seconds later. The
// leader must still fence the session a session_lease after the renewal it
// processed, not dead_wait after the duplicate.
func TestADuplicateHeartbeatDoesNotDelayAFencePastSessionLease(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	r.tick(sec)
	r.sessStep()
	r.renew(c, r.now)
	r.tick(sec)
	r.sessStep()
	last := r.now
	answered, arrived := c.req, c.arrived
	r.renew(c, last)
	dup := SessionBeat{Session: c.id, Request: c.req, Sent: last, Answered: answered, Arrived: arrived}
	for r.now < last+2*sec {
		r.tick(sec / 10)
		r.sessStep()
	}
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &dup, &a) || a.Status != SessionRenewed {
		t.Fatalf("the duplicate heartbeat was answered %+v", a)
	}
	for !r.fenced(c.id) && r.now < last+DeadWait+4*sec {
		r.tick(sec / 10)
		r.sessStep()
	}
	if took := r.now - last; took < SessionLease || took > SessionLease+sec/5 {
		t.Errorf("the dead daemon's session was fenced %v after its last renewal, want %v", took, SessionLease)
	}
}

// A session's predecessor sends a heartbeat that arrives late, after its successor
// has resumed the session and renewed it twice under a new incarnation. The
// successor then dies without another heartbeat. The late predecessor heartbeat
// must change nothing: the leader fences the session a session_lease after the
// successor's last renewal, not dead_wait.
func TestALatePredecessorsHeartbeatDoesNotDelayTheFencePastSessionLease(t *testing.T) {
	r := newCtlRun(t)
	id := r.startSessions(1)[0].id
	dead := &byeClient{SessionClient: NewSessionClient(clientLease, 0, 5<<32, core.NewRand(1)), r: r}
	dead.id = id
	dead.renew()
	r.tick(sec)
	var late SessionBeat
	if !dead.Beat(core.NodeID{Node: 100 + uint32(r.l)}, r.at(), &late) {
		t.Fatal("no heartbeat is due")
	}
	next := &byeClient{SessionClient: NewSessionClient(clientLease, 0, 4<<32, core.NewRand(2)), r: r}
	next.Resume(id, 2)
	next.renew()
	next.renew()
	r.sessStep()
	last := r.now
	r.tick(sec / 10)
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &late, &a) || a.Status == SessionRenewed {
		t.Fatalf("the late predecessor heartbeat was answered %+v, want an answer that gives no lease", a)
	}
	for !r.fenced(id) && r.now < last+2*DeadWait {
		r.tick(sec / 10)
		r.sessStep()
	}
	took := r.now - last
	if took < SessionLease || took > SessionLease+sec/5 {
		t.Fatalf("session %d fenced %.1f s after the successor's last renewal, want %.1f s, not dead_wait",
			id, float64(took)/1e6, float64(SessionLease)/1e6)
	}
}

// A daemon renews three times, with its second answer delayed until after its third answer
// arrived. It sends one more heartbeat and dies: the leader must still fence the session a
// session_lease after that renewal, not dead_wait, because the late older answer must not replace
// the newer one the daemon already got.
func TestALateOlderAnswerDoesNotDelayAFencePastSessionLease(t *testing.T) {
	r := newCtlRun(t)
	sc := NewSessionClient(clientLease, 3, 1<<32, core.NewRand(1))
	req, _ := sc.Starting()
	r.ctl.StartSession(3, req)
	out := r.sessStep()
	if len(out.Started) != 1 || !sc.Started(out.Started[0].Request, out.Started[0].ID) {
		t.Fatalf("start answered %+v", out.Started)
	}
	r.sessStep()
	g := core.NodeID{Node: 100 + uint32(r.l)}
	beat := func() SessionAnswer {
		t.Helper()
		var b SessionBeat
		if !sc.Beat(g, r.at(), &b) {
			t.Fatal("no heartbeat is due")
		}
		var a SessionAnswer
		if !r.ctl.Renew(r.at(), true, &b, &a) || a.Status != SessionRenewed {
			t.Fatalf("heartbeat answered %+v", a)
		}
		return a
	}
	r.tick(sec)
	a1 := beat()
	sc.Answer(g, 1, &a1, r.at())
	r.tick(sec)
	a2 := beat()
	r.tick(sec)
	a3 := beat()
	sc.Answer(g, 1, &a3, r.at())
	r.tick(sec - 1_000)
	sc.Answer(g, 1, &a2, r.at())
	r.tick(1_000)
	_ = beat()
	last, id := r.now, sc.Session()
	for !r.fenced(id) && r.now < last+2*DeadWait {
		r.tick(sec / 10)
		r.sessStep()
	}
	if took := r.now - last; took > SessionLease+sec/10 {
		t.Fatalf("session fenced %v after its last renewal, want %v", took, SessionLease)
	}
}
