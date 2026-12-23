package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// byeClient is a daemon's session client on the leader's clocks, and the leader lease it last heard.
type byeClient struct {
	*SessionClient
	r      *ctlRun
	issuer Issuer
}

func (r *ctlRun) byeClient(session, inc uint64, plant clientPlants) *byeClient {
	c := &byeClient{SessionClient: NewSessionClient(clientLease, 0, inc<<32, core.NewRand(inc)), r: r}
	c.plant = plant
	c.id = session
	if inc > 1 {
		c.Resume(session, inc)
	}
	return c
}

func (c *byeClient) take(b *SessionBeat) SessionStatus {
	var a SessionAnswer
	if !c.r.ctl.Renew(c.r.at(), true, b, &a) {
		return 0
	}
	c.issuer = a.Issuer
	c.Answer(core.NodeID{Node: 100 + uint32(c.r.l)}, 1, &a, c.r.at())
	return a.Status
}

// renew has the client hold a lease of the leader's: the second renewal gives it.
func (c *byeClient) renew() {
	c.r.t.Helper()
	for range 2 {
		c.r.tick(sec)
		var b SessionBeat
		if !c.Beat(core.NodeID{Node: 100 + uint32(c.r.l)}, c.r.at(), &b) || c.take(&b) != SessionRenewed {
			c.r.t.Fatal("a heartbeat was not renewed")
		}
	}
	if !c.Leased(c.r.at()) {
		c.r.t.Fatal("no lease after two renewals")
	}
}

func (c *byeClient) goodbye() *SessionBeat {
	c.r.t.Helper()
	var b SessionBeat
	if !c.Goodbye(c.r.at(), c.issuer, &b) {
		c.r.t.Fatal("no goodbye is due")
	}
	return &b
}

func (c *byeClient) leasedAndFenced() bool { return c.Leased(c.r.at()) && c.r.fenced(c.id) }

// A daemon that stops for good ends its lease and says goodbye: the leader's next step fences the
// session, the goodbye sent again learns it, and the daemon has left, asking for no new session.
// Another session of the leader's lives on. One that kept its lease (neg-bye-leased) would hold it
// under its fence.
func TestAGoodbyeFencesTheSessionAtOnce(t *testing.T) {
	for _, plant := range []clientPlants{{}, {byeLeased: true}} {
		r := newCtlRun(t)
		cs := r.startSessions(2)
		c := r.byeClient(cs[0].id, 1, plant)
		c.renew()
		c.Leave(r.now)
		if st := c.take(c.goodbye()); st != SessionHeld || c.Left() {
			t.Fatalf("the goodbye was answered %d, left %v", st, c.Left())
		}
		r.sessStep()
		if !r.fenced(c.id) || r.fenced(cs[1].id) {
			t.Fatalf("after the next step session %d fenced %v, the other %v", c.id, r.fenced(c.id), r.fenced(cs[1].id))
		}
		if got := c.leasedAndFenced(); got != plant.byeLeased {
			t.Fatalf("plant %+v: fenced under its lease: %v", plant, got)
		}
		r.tick(sec / 10)
		if st := c.take(c.goodbye()); st != SessionFenced || !c.Left() {
			t.Fatalf("the goodbye sent again was answered %d, left %v", st, c.Left())
		}
		if _, ok := c.Starting(); ok {
			t.Fatal("a daemon that left asks for a new session")
		}
		r.tick(sec / 10)
		if b := (SessionBeat{}); c.Goodbye(r.at(), c.issuer, &b) {
			t.Fatalf("a daemon that left says goodbye for session %d", b.Session)
		}
	}
}

// An answer to a renewal that comes after the goodbye gives the daemon no lease.
func TestALateRenewalGivesALeavingDaemonNoLease(t *testing.T) {
	r := newCtlRun(t)
	c := r.byeClient(r.startSessions(1)[0].id, 1, clientPlants{})
	c.renew()
	r.tick(sec)
	at := core.NodeID{Node: 100 + uint32(r.l)}
	var b SessionBeat
	var a SessionAnswer
	if !c.Beat(at, r.at(), &b) || !r.ctl.Renew(r.at(), true, &b, &a) || a.Status != SessionRenewed {
		t.Fatal("not renewed")
	}
	c.Leave(r.now)
	c.goodbye()
	c.Answer(at, 1, &a, r.at())
	if c.Leased(r.at()) {
		t.Fatal("a daemon that said goodbye took a lease")
	}
}

// A goodbye lost to a failover is asked for again: the new leader does not take one that names the
// old lease, answers it with its own, and takes the next. No session waits for its lease.
func TestANewLeaderTakesTheSecondGoodbye(t *testing.T) {
	r := newCtlRun(t)
	c := r.byeClient(r.startSessions(1)[0].id, 1, clientPlants{})
	c.renew()
	r.failover()
	r.sessStep()
	c.Leave(r.now)
	for i, want := range []bool{false, true} {
		if st := c.take(c.goodbye()); st != SessionHeld {
			t.Fatalf("goodbye %d answered %d", i, st)
		}
		r.sessStep()
		if r.fenced(c.id) != want {
			t.Fatalf("fenced %v after goodbye %d", r.fenced(c.id), i)
		}
		r.tick(sec / 10)
	}
}

// A dead daemon's goodbye that arrives late does not fence the successor that resumed its session
// and holds a lease: not once the leader heard the successor, before its incarnation commits or
// after (neg-bye-late), and not at a new leader that never heard it (neg-bye-old-lease).
func TestALateGoodbyeFencesNoSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name                string
		committed, failover bool
		plant               sessionPlants
	}{
		{"staged", false, false, sessionPlants{byeAnyInc: true}},
		{"committed", true, false, sessionPlants{byeAnyInc: true}},
		{"new leader", false, true, sessionPlants{byeAnyLease: true}},
	} {
		for _, plant := range []sessionPlants{{}, tc.plant} {
			r := newCtlRun(t)
			dead := r.byeClient(r.startSessions(1)[0].id, 1, clientPlants{})
			dead.renew()
			dead.Leave(r.now)
			late := dead.goodbye()
			next := r.byeClient(dead.id, 2, clientPlants{})
			next.renew()
			if tc.committed {
				r.sessStep()
			}
			if tc.failover {
				r.failover()
				r.sessStep()
			}
			r.ctl.plant = plant
			var a SessionAnswer
			if !r.ctl.Renew(r.at(), true, late, &a) {
				t.Fatalf("%s: the late goodbye was not answered", tc.name)
			}
			r.sessStep()
			if got, planted := next.leasedAndFenced(), plant != (sessionPlants{}); got != planted {
				t.Errorf("%s, planted %v: the successor fenced under its lease: %v", tc.name, planted, got)
			}
		}
	}
}

// A successor whose heartbeat comes between a goodbye the leader took and the fence gets no lease,
// and a lease the leader lost and regained forgets the goodbye, as another leader may have renewed a
// successor meanwhile.
func TestATakenGoodbyeRenewsNobodyAndEndsWithTheLeaderLease(t *testing.T) {
	r := newCtlRun(t)
	c := r.byeClient(r.startSessions(1)[0].id, 1, clientPlants{})
	c.renew()
	c.Leave(r.now)
	c.take(c.goodbye())
	next := r.byeClient(c.id, 2, clientPlants{})
	var b SessionBeat
	if !next.Beat(core.NodeID{Node: 100}, r.at(), &b) || next.take(&b) != SessionHeld {
		t.Fatal("a successor was renewed after the leader took the goodbye")
	}
	r.settle(&ControlInputs{Raw: r.raw})
	r.sessStep()
	if r.fenced(c.id) {
		t.Fatal("a goodbye outlived the leader lease that took it")
	}
}

// The goodbye is no renewal: one the leader cannot take leaves the session to its lease.
func TestAGoodbyeNotTakenRenewsNothing(t *testing.T) {
	r := newCtlRun(t)
	c := r.byeClient(r.startSessions(1)[0].id, 1, clientPlants{})
	c.renew()
	last := r.now
	c.Leave(r.now)
	for r.now < last+SessionLease+sec {
		b := SessionBeat{Session: c.id, Incarnation: 1, Request: c.base | uint64(r.now), Leaving: true}
		var a SessionAnswer
		if !r.ctl.Renew(lease.Time{Boot: r.now, Raw: r.raw}, true, &b, &a) {
			t.Fatal("not answered")
		}
		r.sessStep()
		r.tick(sec)
	}
	if !r.fenced(c.id) {
		t.Fatal("goodbyes kept the session alive")
	}
}
