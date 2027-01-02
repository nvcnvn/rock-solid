package meta

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A new leader's lease starts before its first Step, and the page says it refuses every owner's
// eviction ask for a session_lease after that start, and lists the refused ask in its facts. Here
// an owner's ask arrives before the new leader has stepped once, while a healthy session renews
// every second under the new leader.
func TestANewLeadersEvictionAskIsBarredBeforeItsFirstLeaseStep(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	for range SessionLease / sec {
		r.tick(sec)
		if st := r.renew(c, r.now); st != SessionRenewed {
			t.Fatalf("answer %d", st)
		}
	}
	r.failover()
	err := r.ctl.Evict(c.id, 7, r.now)
	evicting, refused := false, false
	r.ctl.Evicting(r.at(), func(id uint64, by uint32, since, left core.Tick) {
		evicting = evicting || id == c.id
	})
	r.ctl.Refused(r.now, func(id uint64, by uint32, at core.Tick, waits bool) {
		refused = refused || id == c.id && by == 7
	})
	r.tick(sec)
	r.sessStep()
	st := r.renew(c, r.now)
	if !errors.Is(err, ErrBarred) || evicting || !refused || st != SessionRenewed {
		t.Fatalf("a new leader took an eviction ask before its first step under its lease: err %v, evicting %v, listed refused %v, renewal answer %d", err, evicting, refused, st)
	}
}

// A healthy daemon renews its session past the leader's first lease, then the leader's loop stands
// still for more than stallAfter. An owner's ask to evict the session arrives as the first input
// after the stall, and the daemon renews again every second. The leader must not evict the session
// for its own stall: the renewals stay answered and the session is not fenced.
func TestALeadersOwnStallDoesNotEvictARenewingSession(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	for range SessionLease/sec + 1 {
		r.tick(sec)
		if st := r.renew(c, r.now); st != SessionRenewed {
			t.Fatalf("renewal answered %d before the stall", st)
		}
		r.sessStep()
	}

	r.tick(3 * sec)
	_ = r.ctl.Evict(c.id, 7, r.now)
	for range SessionLease/sec + 2 {
		r.tick(sec)
		if st := r.renew(c, r.now); st != SessionRenewed {
			t.Fatalf("after the leader's own 3 s stall, the healthy daemon's renewal was answered %d, not renewed", st)
		}
		r.sessStep()
	}
	if r.fenced(c.id) {
		t.Fatal("after the leader's own 3 s stall, the renewing session was fenced")
	}
}

// A leader whose lease lapsed refuses an eviction ask until it serves under a lease again, which forgets every
// eviction, rather than take the ask and forget it unlisted.
func TestALeaderWithoutItsLeaseBarsAnEvictionAsk(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	for range SessionLease/sec + 1 {
		r.tick(sec)
		r.renew(c, r.now)
		r.sessStep()
	}
	var a SessionAnswer
	if r.ctl.Renew(r.at(), false, &SessionBeat{Session: c.id, Request: c.req + 1}, &a) {
		t.Fatal("a leader without its lease answered a heartbeat")
	}
	if err := r.ctl.Evict(c.id, 7, r.now); !errors.Is(err, ErrBarred) {
		t.Fatalf("an eviction asked of a leader without its lease: %v, want ErrBarred", err)
	}
}
