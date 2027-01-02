package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// beatAnswer sends g's heartbeat req and answers it with grant from issuer.
func beatAnswer(g *GrantClient, req uint64, from Issuer, grant uint64) bool {
	b := SessionBeat{Request: req}
	g.Beat(&b)
	return g.Answer(&SessionAnswer{Request: req, Status: SessionRenewed, Issuer: from, Grants: []PoolGrant{{Pool: 1, Grant: grant}}})
}

// An answer is taken only from a request newer than the last taken and an issuer not older than
// the one held: an old leader's late answer, or an earlier request's, changes no grant.
func TestAGrantAnswerIsTakenOnlyFromANewerRequestAndAnIssuerNotOlder(t *testing.T) {
	var g GrantClient
	g.Buffer(1, 0, 0)
	newer, older := Issuer{Term: 3, Start: 10}, Issuer{Term: 2, Start: 99}
	if !beatAnswer(&g, 5, newer, 100) {
		t.Fatal("the first answer was not taken")
	}
	if beatAnswer(&g, 6, older, 500) {
		t.Error("an older issuer's answer was taken")
	}
	if beatAnswer(&g, 4, newer, 500) {
		t.Error("an earlier request's answer was taken")
	}
	if beatAnswer(&g, 7, Issuer{Term: 3, Start: 9}, 500) {
		t.Error("an answer of an earlier lease in the same term was taken")
	}
	if grant, _, _ := g.Granted(1); grant != 100 {
		t.Errorf("grant %d, want 100", grant)
	}
	b := SessionBeat{Request: 8}
	g.Beat(&b)
	if b.Issuer != newer || b.Pools[0].Held != 100 {
		t.Errorf("heartbeat echoes %+v of %+v, want 100 of %+v", b.Pools[0], b.Issuer, newer)
	}
}

// A daemon's first heartbeat in a session newer than its grant's holds no grant and drops it, as
// when an owner refuses a write as fenced before the leader's fence answer, which ends every grant,
// arrives: the write-back run's new sessions all come after that answer.
func TestANewSessionsFirstHeartbeatHoldsNoGrant(t *testing.T) {
	var g GrantClient
	g.Buffer(1, 0, 0)
	b := SessionBeat{Session: 1, Request: 1}
	g.Beat(&b)
	g.Answer(&SessionAnswer{Request: 1, Status: SessionRenewed, Grants: []PoolGrant{{Pool: 1, Grant: 100}}})
	b = SessionBeat{Session: 2, Request: 2}
	g.Beat(&b)
	if grant, _, _ := g.Granted(1); b.Pools[0].Held != 0 || grant != 0 {
		t.Errorf("session 2's first heartbeat holds %d, the daemon %d, of session 1's grant of 100", b.Pools[0].Held, grant)
	}
}

// A successor's first heartbeat, in its predecessor's session, reports the blocks it found buffered and holds no grant. It
// buffers nothing more until a grant covers them as well, and a flush of them is reported as any other's.
func TestASuccessorsFirstHeartbeatCountsItsKeptBlocks(t *testing.T) {
	var g GrantClient
	g.Adopt(2, 60)
	g.Adopt(2, 40)
	b := SessionBeat{Session: 1, Request: 1}
	g.Beat(&b)
	if len(b.Pools) != 1 || b.Pools[0] != (PoolBeat{Pool: 2, Ask: 100, Buffered: 100}) {
		t.Fatalf("the first heartbeat reports %+v, want pool 2 with 100 blocks buffered and no grant held", b.Pools)
	}
	if g.Buffer(2, 1, 0) {
		t.Fatal("a write is buffered under no grant")
	}
	g.Answer(&SessionAnswer{Request: 1, Status: SessionRenewed, Grants: []PoolGrant{{Pool: 2, Grant: 100}}})
	if g.Buffer(2, 1, 0) {
		t.Fatal("a write is buffered though the kept blocks fill the grant")
	}
	g.Flushed(2, 40)
	if !g.Buffer(2, 40, 0) || g.Buffer(2, 1, 0) {
		t.Fatal("a flush of kept blocks gives back other than its own 40")
	}
	b = SessionBeat{Session: 1, Request: 2}
	g.Beat(&b)
	if p := b.Pools[0]; p.Buffered != 100 || p.Flushed != 40 || p.Held != 100 {
		t.Fatalf("the next heartbeat reports %+v", p)
	}
}

// A daemon buffers within its grant and (1 + k) grants of flushes since the send of the answered
// heartbeat, sends its heartbeat early at half that, buffers nothing new under a grant below what
// it holds until it drains below it, and asks for what it holds and its last second of writes.
func TestADaemonBuffersOnlyUnderItsGrantAndBudget(t *testing.T) {
	var g GrantClient
	if g.Buffer(1, 1, 0) {
		t.Fatal("buffered with no grant")
	}
	beatAnswer(&g, 1, Issuer{}, 10)
	if !g.Buffer(1, 10, 1) {
		t.Fatal("not buffered to the grant")
	}
	if g.Flushed(1, 9); g.Due() {
		t.Error("a heartbeat due before one grant flushed")
	}
	if g.Buffer(1, 10, 2) {
		t.Fatal("buffered past the grant")
	}
	if g.Flushed(1, 1); !g.Due() {
		t.Error("no early heartbeat at one grant flushed")
	}
	for range 2 {
		if !g.Buffer(1, 10, 3) {
			t.Fatal("not buffered within the budget")
		}
		g.Flushed(1, 10)
	}
	if g.Buffer(1, 1, 4) {
		t.Error("buffered past (1 + k) grants since the window began")
	}
	b := SessionBeat{Request: 2}
	g.Beat(&b)
	if p := b.Pools[0]; p.Flushed != 30 || p.Ask != 42 || p.Buffered != 0 {
		t.Errorf("heartbeat %+v, want 30 flushed and an ask of 42", p)
	}
	g.Answer(&SessionAnswer{Request: 2, Status: SessionRenewed, Grants: []PoolGrant{{Pool: 1, Grant: 10}}})
	g.Buffer(1, 10, 5)
	beatAnswer(&g, 3, Issuer{}, 4)
	if g.Buffer(1, 1, 6) {
		t.Error("buffered under a grant below what is held")
	}
	g.Flushed(1, 7)
	if !g.Buffer(1, 1, 7) {
		t.Error("not buffered once drained below the grant")
	}
}

// A write Buffer refuses makes a heartbeat due at once, and the next one after an answer that gave all its
// heartbeat asked for; after one that gave less, as from a full pool, only the regular heartbeats ask, until one
// of them is given its ask, or a new session starts.
func TestARefusedWriteAsksForRoomAtOnceUnlessThePoolHadNone(t *testing.T) {
	var g GrantClient
	refuse := func(want bool, when string) {
		t.Helper()
		if g.Buffer(1, 50, 0) {
			t.Fatalf("%s: a write past the grant was buffered", when)
		}
		if g.Due() != want {
			t.Errorf("%s: a refused write makes a heartbeat due: %v, want %v", when, !want, want)
		}
	}
	refuse(true, "before any answer")
	b := SessionBeat{Request: 1}
	if g.Beat(&b); g.Due() {
		t.Error("due again once asked")
	}
	g.Answer(&SessionAnswer{Request: 1, Status: SessionRenewed, Grants: []PoolGrant{{Pool: 1, Grant: 49}}})
	if g.Due() {
		t.Error("an answer alone makes a heartbeat due")
	}
	refuse(false, "after an answer short of the ask")
	beatAnswer(&g, 2, Issuer{}, 49)
	refuse(false, "after a second short answer")
	g.pools[0].cur = 0
	beatAnswer(&g, 3, Issuer{}, 0)
	refuse(true, "after an idle daemon was given the nothing it asked for")
	beatAnswer(&g, 4, Issuer{}, 1)
	refuse(false, "after a short answer")
	b = SessionBeat{Session: 9, Request: 5}
	g.Beat(&b)
	refuse(true, "in a new session")
}

// An early heartbeat goes only with no heartbeat unanswered and rate_gap since the last answer
// arrived, as the sessions model's SendRenewal allows.
func TestAnEarlyHeartbeatWaitsForTheLastAnswerAndRateGap(t *testing.T) {
	s := NewSessionClient(ClientLease, 1, 0, core.NewRand(1))
	start, _ := s.Starting()
	s.Started(start, 7)
	leader := core.NodeID{Node: 9}
	var b SessionBeat
	if !s.Beat(leader, lease.Time{Boot: 10, Raw: 10}, &b) {
		t.Fatal("no first heartbeat")
	}
	if s.BeatEarly(leader, lease.Time{Boot: 20, Raw: 20}, &b) {
		t.Error("an early heartbeat went with one unanswered")
	}
	s.Answer(leader, 1, &SessionAnswer{Request: b.Request, Status: SessionRenewed, Raw: 15}, lease.Time{Boot: 30, Raw: 30})
	if s.BeatEarly(leader, lease.Time{Boot: 29 + ClientLease.RateGap, Raw: 29 + ClientLease.RateGap}, &b) {
		t.Error("an early heartbeat went within rate_gap of the last answer")
	}
	if !s.BeatEarly(leader, lease.Time{Boot: 30 + ClientLease.RateGap, Raw: 30 + ClientLease.RateGap}, &b) || b.Session != 7 {
		t.Errorf("no early heartbeat rate_gap after the last answer: %+v", b)
	}
}

// A heartbeat reports the pool's flushes counted since the daemon's start, not since the last
// heartbeat, so the leader loses no report with a heartbeat; planted, it reports the latter.
func TestAHeartbeatReportsItsFlushesCumulatively(t *testing.T) {
	for _, plant := range []bool{false, true} {
		g := GrantClient{plant: grantClientPlants{sinceBeat: plant}}
		g.Flushed(1, 3)
		var b SessionBeat
		g.Beat(&b)
		g.Flushed(1, 2)
		b = SessionBeat{Request: 1}
		g.Beat(&b)
		if got := b.Pools[0].Flushed; got == 5 == plant {
			t.Errorf("planted %v: the second heartbeat reported %d flushed, the daemon flushed 5", plant, got)
		}
	}
}

// An answer to a heartbeat older than the last MaxUnanswered sent, whose flush count the pool no
// longer keeps, is taken for no grant: the daemon does not go on with the grant before it, which
// the issuer no longer counts it holding.
func TestAnAnswerPastTheUnansweredWindowIsTakenForNoGrant(t *testing.T) {
	var g GrantClient
	g.Buffer(1, 0, 0)
	from := Issuer{Term: 3, Start: 10}
	beatAnswer(&g, 1, from, 100)
	for req := uint64(2); req <= 2+MaxUnanswered; req++ {
		b := SessionBeat{Request: req}
		g.Beat(&b)
	}
	if !g.Answer(&SessionAnswer{Request: 2, Status: SessionRenewed, Issuer: from, Grants: []PoolGrant{{Pool: 1, Grant: 50}}}) {
		t.Fatal("the answer was not taken")
	}
	if grant, _, _ := g.Granted(1); grant != 0 {
		t.Errorf("grant %d after an answer past the window, want 0", grant)
	}
}

// Flushes between a heartbeat's send and its answer's arrival count in the window that the answer's grant opens, as the
// leader counts from what the heartbeat reported; with the window counted from the arrival (the fromReply plant) they
// land beside a whole new window.
func TestFlushesBeforeAnAnswerArrivesCountInItsWindow(t *testing.T) {
	for _, plant := range []bool{false, true} {
		g := GrantClient{plant: grantClientPlants{fromReply: plant}}
		g.Buffer(1, 0, 0)
		beatAnswer(&g, 1, Issuer{}, 10)
		b := SessionBeat{Request: 2}
		g.Beat(&b)
		landed := uint64(0)
		fill := func() {
			for g.Buffer(1, 10, 1) {
				g.Flushed(1, 10)
				landed += 10
			}
		}
		fill()
		g.Answer(&SessionAnswer{Request: 2, Status: SessionRenewed, Grants: []PoolGrant{{Pool: 1, Grant: 10}}})
		fill()
		if want := uint64((1 + ReuseBudget) * 10); (landed > want) != plant {
			t.Errorf("planted %v: %d blocks flushed since the heartbeat's send, the leader counts %d", plant, landed, want)
		}
	}
}

// A daemon that holds more buffered than its new grant buffers nothing until it drained below the grant, and then only up to it;
// one that takes what it holds for its grant (the floorReused plant) goes on under the old size.
func TestAGrantBelowWhatIsBufferedIsNotRaisedToIt(t *testing.T) {
	for _, plant := range []bool{false, true} {
		g := GrantClient{plant: grantClientPlants{floorReused: plant}}
		g.Buffer(1, 0, 0)
		beatAnswer(&g, 1, Issuer{}, 10)
		if !g.Buffer(1, 10, 1) {
			t.Fatal("not buffered within the grant")
		}
		beatAnswer(&g, 2, Issuer{}, 4)
		g.Flushed(1, 7)
		if got := g.Buffer(1, 2, 2); got != plant {
			t.Errorf("planted %v: 2 blocks buffered beside 3 under a grant of 4: %v", plant, got)
		}
	}
}
