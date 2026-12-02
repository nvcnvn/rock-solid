package meta

import "testing"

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
	if grant, _ := g.Granted(1); grant != 100 {
		t.Errorf("grant %d, want 100", grant)
	}
	b := SessionBeat{Request: 8}
	g.Beat(&b)
	if b.Issuer != newer || b.Pools[0].Held != 100 {
		t.Errorf("heartbeat echoes %+v of %+v, want 100 of %+v", b.Pools[0], b.Issuer, newer)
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
	if !g.Buffer(1, 10, 1) || g.Buffer(1, 1, 2) {
		t.Fatal("not buffered exactly to the grant")
	}
	if g.Flushed(1, 9) || !g.Flushed(1, 1) {
		t.Error("no early heartbeat exactly at one grant flushed")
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
	if p := b.Pools[0]; p.Flushed != 30 || p.Ask != 33 || p.Buffered != 0 {
		t.Errorf("heartbeat %+v, want 30 flushed and an ask of 33", p)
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
