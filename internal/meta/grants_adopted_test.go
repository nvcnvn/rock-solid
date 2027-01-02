package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// grantMount is a mount's daemon beside a grantRun: its session's heartbeats and its GrantClient.
type grantMount struct {
	sessClient
	r    *grantRun
	gc   GrantClient
	inc  uint64
	dead bool
}

func (m *grantMount) beat() SessionBeat {
	m.req++
	b := SessionBeat{Session: m.id, Incarnation: m.inc, Request: m.req, Sent: m.r.raw, Answered: m.answered, Arrived: m.arrived}
	m.gc.Beat(&b)
	return b
}

// ask gives b to the leader, and returns its answer.
func (m *grantMount) ask(b SessionBeat) SessionAnswer {
	m.r.t.Helper()
	var a SessionAnswer
	if !m.r.ctl.Renew(m.r.at(), true, &b, &a) {
		m.r.t.Fatal("no answer under the leader lease")
	}
	return a
}

func (m *grantMount) take(a SessionAnswer) {
	// As SessionClient.Answer does, also for one the grants take no more.
	m.answered, m.arrived = a.Request, m.r.raw
	m.gc.Answer(&a)
}

func (m *grantMount) renew() { m.r.t.Helper(); m.take(m.ask(m.beat())) }

// writes has the daemon write n blocks to pool p and flush them.
func (m *grantMount) writes(p core.PoolID, n uint64) {
	if m.gc.Buffer(p, n, m.r.now) {
		m.gc.Flushed(p, n)
	}
}

// restart is the daemon killed, with what it held, and its successor resuming the session.
func (m *grantMount) restart() {
	m.gc, m.inc, m.req, m.answered, m.arrived = GrantClient{}, m.inc+1, m.req+1000, 0, 0
}

// grantMounts is n mounts on a pool with room for less than one mount's whole write-back buffer, each holding a grant.
func grantMounts(t *testing.T, n int) (*grantRun, []*grantMount) {
	r := newGrantRun(t, mib(4096), 0, 90, n, mib(3500))
	var ms []*grantMount
	for _, c := range r.sess {
		ms = append(ms, &grantMount{sessClient: *c, r: r, inc: 1})
	}
	for range 3 {
		for _, m := range ms {
			m.writes(1, mib(8))
			m.renew()
		}
		r.tick(sec)
		r.fills()
	}
	for i, m := range ms {
		if g, _, _ := m.gc.Granted(1); g == 0 {
			t.Fatalf("mount %d holds no grant", i)
		}
	}
	return r, ms
}

// leaderChange has another replica lead, step under its lease and hear each disk's fill of its own term.
func (r *grantRun) leaderChange() {
	r.failover()
	r.hearAll()
	r.opened()
	for range 2 {
		r.tick(FillCover)
		r.fills()
	}
}

// acked has every node say it holds the session table, so that a fence is acknowledged.
func (r *grantRun) acked() {
	for n, nr := range r.reports {
		nr.Sessions = r.ctl.SessionTable().Version
		r.reports[n] = nr
	}
}

// mountsHold is what the live mounts hold in pool p: the larger of each one's grant and what it has buffered.
func mountsHold(ms []*grantMount, p core.PoolID) (sum uint64) {
	for _, m := range ms {
		if g, b, _ := m.gc.Granted(p); !m.dead {
			sum += max(g, b)
		}
	}
	return sum
}

// #637: after a change of the control plane's leader, a pool's writes wait for the mounts the new leader has not heard
// from, for 35 s at most, whatever the mounts' daemons do meanwhile. Each case leaves its mounts renewing once a second, or
// dead. The leader counts them at no less than they hold all the while, and in the end at that.
func TestWritesWaitForMountsNotHeardFromNoLongerThanStatusSays(t *testing.T) {
	const promised = 35 * sec
	for _, c := range []struct {
		name string
		// after goes on from the leader change's end.
		after func(r *grantRun, ms []*grantMount)
	}{
		{"a daemon dies after its first heartbeat to the leader, and its successor writes nothing", func(r *grantRun, ms []*grantMount) {
			ms[0].renew()
			ms[0].restart()
		}},
		{"a dead daemon's heartbeat arrives after its successor's", func(r *grantRun, ms []*grantMount) {
			late := ms[0].beat()
			ms[0].restart()
			ms[0].renew()
			ms[0].renew()
			ms[0].ask(late)
		}},
		{"the leader changes again once the successor renewed", func(r *grantRun, ms []*grantMount) {
			late := ms[0].beat()
			ms[0].renew()
			ms[0].restart()
			ms[0].renew()
			r.leaderChange()
			ms[0].ask(late)
		}},
		{"the successor writes little", func(r *grantRun, ms []*grantMount) {
			ms[0].renew()
			ms[0].restart()
			ms[0].writes(1, 1)
		}},
		{"the successor writes to another pool", func(r *grantRun, ms []*grantMount) {
			ms[0].renew()
			ms[0].restart()
			ms[0].writes(2, 1)
		}},
		{"the successor dies too, and its session is fenced", func(r *grantRun, ms []*grantMount) {
			ms[0].renew()
			ms[0].restart()
			ms[0].renew()
			ms[0].dead = true
		}},
		{"a daemon that never wrote", func(r *grantRun, ms []*grantMount) {
			ms[0].restart()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, ms := grantMounts(t, 2)
			r.leaderChange()
			from := r.now
			if !r.ctl.WritesWait(1) {
				t.Fatal("the pool's writes do not wait for the mounts: the case shows nothing")
			}
			c.after(r, ms)
			ended := core.Tick(0)
			for ; r.now < from+promised; r.tick(sec) {
				for _, m := range ms {
					if !m.dead {
						m.renew()
					}
					if n, _ := r.ctl.Unheard(1); n == 0 && r.ctl.WritesWait(1) {
						t.Fatalf("%d s after the change writes wait for 0 mounts", (r.now-from)/sec)
					}
					if r.ctl.poolGrant(1).total != r.ctl.Granted(1) {
						t.Fatalf("the running total is %d, the count %d", r.ctl.poolGrant(1).total, r.ctl.Granted(1))
					}
				}
				r.acked()
				r.fills()
				if got, held := r.ctl.Granted(1), mountsHold(ms, 1); got < held {
					t.Fatalf("%d s after the change the leader counts %d blocks, and the mounts hold %d", (r.now-from)/sec, got, held)
				}
				if r.ctl.WritesWait(1) {
					ended = 0
				} else if ended == 0 {
					ended = r.now
				}
			}
			n, blocks := r.ctl.Unheard(1)
			if ended == 0 || n != 0 || blocks != 0 {
				t.Errorf("35 s after the change writes wait %v, for %d mounts and %d blocks", r.ctl.WritesWait(1), n, blocks)
			}
			if got, held := r.ctl.Granted(1), mountsHold(ms, 1); got != held {
				t.Errorf("the leader counts %d blocks, the mounts hold %d", got, held)
			}
		})
	}
}

// A daemon killed under a grant, with no change of the leader: its successor, which writes nothing, gives the grant back.
// What the dead one may have landed since its last heartbeat keeps its room until a fill covers it.
func TestASuccessorThatWritesNothingGivesItsPredecessorsGrantBack(t *testing.T) {
	r := availableOf(t, mib(1024), 3)
	var ms []*grantMount
	for _, c := range r.sess {
		ms = append(ms, &grantMount{sessClient: *c, r: r, inc: 1})
	}
	rounds := func(ask uint64, askers ...*grantMount) uint64 {
		for range 3 {
			for r.settle(r.inputs()) {
			}
			r.tick(1)
			for _, m := range ms {
				if slices.Contains(askers, m) {
					m.gc.of(1).cur = ask
				}
				m.renew()
			}
		}
		return mountsHold(askers, 1)
	}
	was := rounds(mib(64), ms[0])
	if was != mib(64) || r.Granted() != was {
		t.Fatalf("the first mount holds %d blocks, the leader counts %d", was, r.Granted())
	}
	ms[0].restart()
	ms[0].renew()
	ms[0].renew()
	if g := r.Granted(); g != 0 {
		t.Fatalf("the leader counts %d blocks for mounts that hold none", g)
	}
	if g, f := rounds(mib(256), ms[1:]...), (1+ReuseBudget)*was; 2*g+f > mib(1024) || g == 0 {
		t.Errorf("the others are granted %v MiB with %v MiB the dead daemon may have landed past the fills, of 1024", inMiB([]uint64{g}), inMiB([]uint64{f}))
	}
	r.tick(FillCover)
	r.fills()
	if g := rounds(mib(256), ms[1:]...); g != mib(512) {
		t.Errorf("the others are granted %v MiB once a fill covers the dead daemon's flushes, want 512", inMiB([]uint64{g}))
	}
}

// A heartbeat that names no pool says nothing of what a later one asked for: a daemon sent it to the old leader's
// follower, then wrote, and an answer of the old leader grants it space once the follower leads and has that first heartbeat.
func TestAHeartbeatThatNamesNoPoolDoesNotHideAnEarlierLeadersGrant(t *testing.T) {
	for _, predecessor := range []bool{false, true} {
		r, ms := grantMounts(t, 2)
		m := ms[0]
		dead := m.beat()
		m.restart()
		m.renew()
		empty := m.beat()
		m.gc.Wrote(1, mib(8), r.now)
		m.renew()
		m.gc.Wrote(1, mib(8), r.now)
		granted := m.ask(m.beat())
		r.leaderChange()
		if predecessor {
			m.ask(dead)
		}
		m.ask(empty)
		m.take(granted)
		if held := mountsHold(ms[:1], 1); held == 0 || r.Granted() < WritebackBuffer+held {
			t.Errorf("the dead daemon's heartbeat first %v: the mount holds %d blocks, the leader counts %d for it and one not heard from", predecessor, held, r.Granted())
		}
	}
}

// A late heartbeat that names no pool, of a dead daemon or of the living one before it wrote, takes nothing from the
// grant the living one holds and buffers under.
func TestALateHeartbeatThatNamesNoPoolKeepsTheGrantCounted(t *testing.T) {
	for _, dead := range []bool{false, true} {
		r := availableOf(t, mib(1024), 1)
		m := &grantMount{sessClient: *r.sess[0], r: r, inc: 1}
		m.renew()
		late := m.beat()
		if dead {
			// Daemons number their heartbeats each from a start of its own: the last two have one number.
			m.restart()
			m.req = late.Request - 3
		}
		for range 3 {
			m.gc.Wrote(1, mib(8), r.now)
			m.renew()
		}
		if !m.gc.Buffer(1, mib(8), r.now) {
			t.Fatal("the daemon may not buffer")
		}
		m.ask(late)
		if g := r.Granted(); g < mib(8) {
			t.Errorf("a dead daemon's %v: the leader counts %d blocks of a mount that has %d buffered", dead, g, mib(8))
		}
	}
}
