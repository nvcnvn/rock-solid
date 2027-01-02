package meta

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// ClientLease is a session's lease as its client holds it: session_lease, renewed every second,
// rate_gap, rate_window, lease_drift, max_margin and lease.HiddenSuspend.
var ClientLease = lease.Config{Lease: SessionLease, Heartbeat: 1_000_000, RateGap: 100_000, Window: 10_000_000,
	Drift: lease.DefaultConfig.Drift, MaxMargin: lease.DefaultConfig.MaxMargin, Resume: lease.DefaultConfig.Resume}

// SessionClient is a client daemon's side of its session: it starts the session, renews it with
// the control-plane leader it is pointed at and counts the lease each leader's answers give, from
// the send of the last answered renewal on both its clocks, within the margin its bound on that
// leader's raw rate needs (lease.Holder), ending every lease on Resumed. Requests wait while it
// holds no lease. A fence, from an answer or a refused write, starts a new session.
type SessionClient struct {
	cfg  lease.Config
	h    *lease.Holder
	node uint32
	// id is the session, 0 while it starts under the start request start, drawn from rng.
	id, start uint64
	rng       *core.Rand
	// inc is the session's incarnation, settled once its table version is acknowledged; base the high bits of its requests, the process start's,
	// seq their count, and first the session's first request: answers below it are an earlier
	// session's.
	inc, base, seq, first, last uint64
	settled                     bool
	// answered is the request of the last answer and arrived its arrival on CLOCK_MONOTONIC_RAW.
	answered uint64
	arrived  core.Tick
	grantors []core.NodeID
	// leaving is set once the daemon stops for good, and byeAt when its goodbye may go next.
	leaving bool
	byeAt   core.Tick
	plant   clientPlants
}

// clientPlants are bugs a test plants in a session's client, each the sessions model's
// counterexample of the same name: a lease counted from an answer's arrival, one that does not end
// lease_drift early, leases kept across Resumed, the step check at 1 + lease_drift / 2, and one
// rate window per leader node across its runs, and a lease kept past the goodbye; and a lease counted
// on CLOCK_BOOTTIME alone.
type clientPlants struct {
	countFromReply, noDrift, ignoreResumed, fixedStepCheck, windowPerNode, bootOnly, byeLeased bool
}

// NewSessionClient is the session client of a daemon on node, holding leases under cfg, which
// draws each start request from rng and numbers its heartbeats above base, the high bits its
// process's start draws.
func NewSessionClient(cfg lease.Config, node uint32, base uint64, rng *core.Rand) *SessionClient {
	s := &SessionClient{cfg: cfg, node: node, base: base, rng: rng}
	s.over()
	return s
}

// over starts a new session: no lease, requests numbered above every earlier one, and a new start
// request of 64 random bits, so that no earlier daemon's start on the node, whose session may still
// be in the table, is taken for it. A client that is leaving asks for none (Starting).
func (s *SessionClient) over() {
	s.inc, s.settled = 1, true
	s.id, s.start, s.first, s.last = 0, s.rng.Uint64(), s.base|(s.seq+1), 0
	s.answered, s.arrived, s.grantors = 0, 0, s.grantors[:0]
	c := s.cfg
	c.Plants = lease.Plants{CountFromReply: s.plant.countFromReply, NoDrift: s.plant.noDrift, HalfStep: s.plant.fixedStepCheck, BootOnly: s.plant.bootOnly}
	s.h = lease.NewHolder(c)
}

// Resume takes over session id under incarnation inc, newer than its predecessor's, as a successor
// adopting its predecessor's mounts does: unsettled until the leader answers that every storage
// node holds the table version that committed inc.
func (s *SessionClient) Resume(id, inc uint64) {
	s.over()
	s.id, s.inc, s.settled = id, inc, false
}

// Settled reports whether every storage node refuses the session's older incarnations' writes, so
// that a successor may close its predecessor's files and answer its drains.
func (s *SessionClient) Settled() bool { return s.settled }

// Starting is the start request to send while the session starts, the same each time it is sent
// again, so that the leader starts one session however often it arrives.
func (s *SessionClient) Starting() (uint64, bool) { return s.start, s.id == 0 && !s.leaving }

// Started takes the answer to a start request, and reports whether it was the one outstanding.
func (s *SessionClient) Started(request, id uint64) bool {
	if s.id != 0 || request != s.start || id == 0 {
		return false
	}
	s.id = id
	return true
}

// Session is the session's ID, 0 while it starts.
func (s *SessionClient) Session() uint64 { return s.id }

// Leased reports whether the client holds a lease at t, which every request waits for.
func (s *SessionClient) Leased(t lease.Time) bool {
	return s.id != 0 && slices.ContainsFunc(s.grantors, func(g core.NodeID) bool { return s.h.Valid(g, t) })
}

// Held is the session's incarnation, its longest lease's time left at t and its last renewal's age, 0 before one.
func (s *SessionClient) Held(t lease.Time) (inc uint64, left, age core.Tick) {
	for _, g := range s.grantors {
		left = max(left, s.h.Left(g, t))
	}
	if s.arrived != 0 {
		age = t.Raw - min(s.arrived, t.Raw)
	}
	return s.inc, left, age
}

// Next is the boot time at which the next heartbeat to leader may be due.
func (s *SessionClient) Next(leader core.NodeID, t lease.Time) core.Tick { return s.h.Next(leader, t) }

// Beat fills b with a heartbeat to leader if one is due at t, under a request above every
// earlier one, a resend included.
func (s *SessionClient) Beat(leader core.NodeID, t lease.Time, b *SessionBeat) bool {
	if s.id == 0 || !s.h.Due(leader, t) {
		return false
	}
	s.beat(leader, t, b)
	return true
}

// BeatEarly fills b with a heartbeat to leader ahead of its time, as space grants ask once a
// daemon used half its reuse budget: only with no heartbeat unanswered and rate_gap since the last
// answer arrived, as the sessions model's SendRenewal allows.
func (s *SessionClient) BeatEarly(leader core.NodeID, t lease.Time, b *SessionBeat) bool {
	if at, ok := s.EarlyAt(t); !ok || at > t.Boot {
		return false
	}
	s.beat(leader, t, b)
	return true
}

// EarlyAt is the boot time from which BeatEarly may send at t, and false while no session is held
// or a heartbeat is unanswered.
func (s *SessionClient) EarlyAt(t lease.Time) (core.Tick, bool) {
	if s.id == 0 || s.answered != s.last {
		return 0, false
	}
	return t.Boot + s.cfg.RateGap - min(s.cfg.RateGap, t.Raw-min(s.arrived, t.Raw)), true
}

func (s *SessionClient) beat(leader core.NodeID, t lease.Time, b *SessionBeat) {
	s.seq++
	req := s.base | s.seq&0xffffffff
	s.last = req
	s.h.Ask(leader, core.RequestID(req), t)
	if !slices.Contains(s.grantors, leader) {
		s.grantors = append(s.grantors, leader)
	}
	*b = SessionBeat{Session: s.id, Incarnation: s.inc, Request: req, Sent: t.Raw, Answered: s.answered, Arrived: s.arrived, Pools: b.Pools[:0]}
}

// Leave ends the client's lease, for a daemon that stops for good and sends nothing more under its
// session: from boot time at on it says goodbye, so that the leader need not wait for the lease to
// run out. No answer gives it a lease again, as it names no grantor any more: it sends no heartbeat
// but Goodbye.
func (s *SessionClient) Leave(at core.Tick) {
	s.leaving, s.byeAt = true, at
	if !s.plant.byeLeased {
		s.grantors = s.grantors[:0]
	}
}

// Left reports whether a client that is leaving has no session any more.
func (s *SessionClient) Left() bool { return s.leaving && s.id == 0 }

// Leaving reports whether the client is leaving, and the boot time its goodbye may go next.
func (s *SessionClient) Leaving() (core.Tick, bool) { return s.byeAt, s.leaving }

// Goodbye fills b with the client's goodbye if one is due at t, sent again each rate_gap until the
// leader answers that the session is fenced; issuer is the leader lease the daemon last heard from.
func (s *SessionClient) Goodbye(t lease.Time, issuer Issuer, b *SessionBeat) bool {
	if s.id == 0 || t.Boot < s.byeAt {
		return false
	}
	s.seq++
	s.last, s.byeAt = s.base|s.seq&0xffffffff, t.Boot+s.cfg.RateGap
	*b = SessionBeat{Session: s.id, Incarnation: s.inc, Request: s.last, Sent: t.Raw, Issuer: issuer, Pools: b.Pools[:0], Leaving: true}
	return true
}

// Answer takes leader's answer a, from its loop's run ID run, arriving at t. A renewal is a grant to
// the lease; a fence starts a new session. It reports whether the grant tripped the step check,
// which ended every lease.
func (s *SessionClient) Answer(leader core.NodeID, run uint64, a *SessionAnswer, t lease.Time) (tripped bool) {
	if s.id == 0 || a.Request < s.first || a.Request > s.last {
		return false
	}
	if a.Request > s.answered {
		s.answered, s.arrived = a.Request, t.Raw
	}
	s.settled = s.settled || a.Incarnation == s.inc
	switch a.Status {
	case SessionRenewed:
		if s.plant.windowPerNode {
			run = 0
		}
		return s.h.OnGrant(leader, lease.Grant{ID: core.RequestID(a.Request), Run: run, Raw: a.Raw}, t)
	case SessionFenced:
		s.over()
	}
	return false
}

// Fenced takes a write refused because session is fenced: if it is this client's, it starts over.
func (s *SessionClient) Fenced(session uint64) {
	if session != 0 && session == s.id {
		s.over()
	}
}

// Resumed ends every lease, since the client's clocks may have stood still.
func (s *SessionClient) Resumed() {
	if !s.plant.ignoreResumed {
		s.h.Resumed()
	}
}
