package meta

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A leader whose clocks run 10% fast over its clients' takes over the moment the old leader
// renewed C: C's lease from the old leader still runs 9.9 s, and the new leader fences C no sooner,
// whether C dies at once, unmeasured, or after two heartbeats that measure it, or after two
// heartbeats between which the new leader stood still for 200 ms with its clocks frozen, or after
// two that measure it and a third sent to the deposed leader, which refuses it, or at once when the
// new leader stepped for 10 s before its lease started.
func TestAFastNewLeaderFencesNoSessionEarly(t *testing.T) {
	for _, c := range []struct {
		measured, deposed bool
		stop, before      core.Tick
	}{{false, false, 0, 0}, {true, false, 0, 0}, {true, false, 200_000, 0}, {true, true, 0, 0}, {false, false, 0, 10 * sec}} {
		if err := fastLeaderRun(t, c.measured, c.deposed, c.stop, c.before, sessionPlants{}); err != nil {
			t.Errorf("measured %v, deposed %v, stop %v, before %v: %v", c.measured, c.deposed, c.stop, c.before, err)
		}
	}
}

// fastLeaderRun renews client C's session with a leader on clocks at C's rate for 5 s, then fails
// over to a leader whose clocks run 10% fast, whose leader lease starts right after the old leader
// renewed C. The new leader steps from then on, or from before earlier while the old leader goes on
// renewing C. C dies then, or after two heartbeats to the new leader, the second measuring it, with
// the new leader standing still for stop between them and then getting Resumed; if deposed, C's
// next heartbeat goes to the deposed leader before C dies. The run fails if C is fenced while a
// lease it holds runs, or is not fenced within 25 s.
func fastLeaderRun(t *testing.T, measured, deposed bool, stop, before core.Tick, pl sessionPlants) error {
	const step = core.Tick(10_000)
	cfg := clientLease
	r := newCtlRun(t)
	r.ctl.plant = pl
	c := r.startSessions(1)[0]
	h := lease.NewHolder(cfg)
	gid := func() core.NodeID { return core.NodeID{Node: 100 + uint32(r.l)} }
	oldG := gid()
	var now core.Tick
	ct := func() lease.Time { return lease.Time{Boot: sec + now, Raw: sec + now} }
	ask := func(ctl *Control, at lease.Time, g core.NodeID, leased bool) bool {
		if !h.Due(g, ct()) {
			return false
		}
		c.req++
		h.Ask(g, core.RequestID(c.req), ct())
		var a SessionAnswer
		if ctl.Renew(at, leased, &SessionBeat{Session: c.id, Request: c.req, Sent: ct().Raw, Answered: c.answered, Arrived: c.arrived}, &a) {
			c.answered, c.arrived = a.Request, ct().Raw
			if a.Status == SessionRenewed {
				h.OnGrant(g, lease.Grant{ID: core.RequestID(a.Request), Run: 1, Raw: a.Raw}, ct())
			}
		}
		return true
	}
	for now = step; !ask(r.ctl, r.at(), gid(), true) || now < 5*sec; now += step {
		r.tick(step)
		if now%(sec/10) == 0 {
			r.sessStep()
		}
	}
	old, oldAt, failed := r.ctl, r.at(), now
	oldT := func() lease.Time { return lease.Time{Boot: oldAt.Boot + now - failed, Raw: oldAt.Raw + now - failed} }
	r.failover()
	r.ctl.plant = pl
	for ; before > 0 && (now < failed+before || !ask(old, oldT(), oldG, true)); now += step {
		if now == failed || now%(sec/10) == 0 {
			r.settle(&ControlInputs{Raw: r.raw})
		}
		r.now, r.raw = r.now+step*11/10, r.raw+step*11/10
	}
	r.sessStep()
	asks := 0
	if measured {
		asks = 2
	}
	var stood core.Tick
	for end := now + 25*sec; now < end; now += step {
		if asks == 1 && stood < stop {
			if stood += step; stood == stop {
				r.ctl.OnEvent(&core.Context{Now: r.now, Raw: r.raw}, &core.Event{Kind: core.EvResumed}, nil)
			}
			continue
		}
		r.now, r.raw = r.now+step*11/10, r.raw+step*11/10
		if now%(sec/10) == 0 {
			r.sessStep()
		}
		if asks > 0 && ask(r.ctl, r.at(), gid(), true) {
			asks--
		} else if asks == 0 && deposed && h.Due(gid(), ct()) && ask(old, oldT(), oldG, false) {
			deposed = false
		}
		if r.fenced(c.id) && (h.Valid(oldG, ct()) || h.Valid(gid(), ct())) {
			return fmt.Errorf("%s: session %d fenced at %v", invSessionLease, c.id, now)
		}
	}
	if !r.fenced(c.id) {
		return fmt.Errorf("session %d never fenced", c.id)
	}
	return nil
}

// leader runs the group until a voter leads, and returns it.
func (r *hostRun) leader() int {
	r.t.Helper()
	for range 500 {
		r.run(raftshard.TickInterval)
		for i, h := range r.hs {
			if h.Err() == nil && h.Shard() != nil && h.Shard().Raft().Leader() == uint64(i)+1 {
				return i
			}
		}
	}
	r.t.Fatal("no voter leads")
	return -1
}
