package meta

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	collector "github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// at is the leader's two clocks.
func (r *ctlRun) at() lease.Time { return lease.Time{Boot: r.now, Raw: r.raw} }

// tick moves both of the leader's clocks on by d.
func (r *ctlRun) tick(d core.Tick) { r.now, r.raw = r.now+d, r.raw+d }

// sessStep steps the control plane at its clocks, holding its lease, and commits what it proposes.
func (r *ctlRun) sessStep() *ControlOutput {
	r.t.Helper()
	r.settle(&ControlInputs{Raw: r.raw, Leased: true})
	return &r.out
}

// sessClient is a client daemon's side of its session's heartbeats.
type sessClient struct {
	id, req, answered uint64
	arrived           core.Tick
}

// startSessions starts n sessions, of daemons on nodes 0 to 4 in turn, commits them, and steps
// again, so the leader has stepped past the commit and answers heartbeats.
func (r *ctlRun) startSessions(n int) []*sessClient {
	r.t.Helper()
	for i := range n {
		r.ctl.StartSession(uint32(i%5), uint64(i)+1)
	}
	var cs []*sessClient
	for _, s := range r.sessStep().Started {
		cs = append(cs, &sessClient{id: s.ID})
	}
	if len(cs) != n {
		r.t.Fatalf("started %d sessions of %d", len(cs), n)
	}
	r.sessStep()
	return cs
}

// renew sends c's heartbeat, sent when the client's raw clock read sent, to the leader holding its
// lease; the answer arrives at once.
func (r *ctlRun) renew(c *sessClient, sent core.Tick) SessionStatus {
	r.t.Helper()
	c.req++
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &SessionBeat{Session: c.id, Request: c.req, Sent: sent, Answered: c.answered, Arrived: c.arrived}, &a) {
		r.t.Fatal("no answer under the leader lease")
	}
	c.answered, c.arrived = a.Request, sent
	return a.Status
}

// fenced reports whether session id is fenced or has left the table.
func (r *ctlRun) fenced(id uint64) bool {
	s := r.ctl.SessionTable()
	i, ok := slices.BinarySearchFunc(s.Sessions, id, cmpSession)
	return !ok || s.Sessions[i].Fenced != 0
}

// A daemon's start commits one key with an ID from a counter; 100 heartbeats renewing 10 sessions
// commit nothing; the sessions due together are fenced as one version, which every node with a
// disk up then holds, so it is acknowledged and the sessions leave the table. A later start does
// not reuse an ID.
func TestASessionStartsRenewsInMemoryAndIsFencedThenAcknowledged(t *testing.T) {
	r := newCtlRun(t)
	cs := r.startSessions(10)
	if cs[0].id != 1 || cs[9].id != 10 {
		t.Fatalf("started IDs %d to %d", cs[0].id, cs[9].id)
	}
	if got := r.load(r.l).SessionTable(); got.Next != 11 || len(got.Sessions) != 10 {
		t.Fatalf("read back %+v", got)
	}
	for i := range 100 {
		r.tick(sec / 10)
		if st := r.renew(cs[i%10], r.now); st != SessionRenewed {
			t.Fatalf("answer %d", st)
		}
		if r.propose(&ControlInputs{Now: r.now, Raw: r.raw, Leased: true}) {
			t.Fatal("a renewal proposed a Txn")
		}
	}
	for r.ctl.SessionTable().Version == 0 {
		r.tick(sec)
		if r.now > 2*DeadWait {
			t.Fatal("never fenced")
		}
		r.hearAll()
		r.sessStep()
	}
	s := r.ctl.SessionTable()
	if s.Version != 1 || slices.ContainsFunc(s.Sessions, func(e SessionEntry) bool { return e.Fenced != 1 }) || !r.out.SessionPush {
		t.Fatalf("fenced %+v push %v", s, r.out.SessionPush)
	}
	for n := range uint32(5) {
		nr := r.reports[n]
		nr.Sessions = 1
		r.heartbeat(&nr)
	}
	r.sessStep()
	if s := r.ctl.SessionTable(); s.Acked != 1 || len(s.Sessions) != 0 || !r.out.SessionPush {
		t.Fatalf("after the acknowledgment %+v, push %v", s, r.out.SessionPush)
	}
	r.ctl.StartSession(2, 11)
	if out := r.sessStep(); out.Started[0].ID != 11 {
		t.Fatalf("reused an ID: %+v", out.Started)
	}
}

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

// A storage node's fetch is answered with the table as storage nodes hold it, the sessions started
// before it included, and only while the leader holds its lease and has stepped under it.
func TestAFetchIsAnsweredOnlyUnderTheLeaderLease(t *testing.T) {
	r := newCtlRun(t)
	if _, ok := r.ctl.FetchAnswer(r.at(), true); ok {
		t.Fatal("answered before stepping under its lease")
	}
	cs := r.startSessions(2)
	st, ok := r.ctl.FetchAnswer(r.at(), true)
	if !ok || st.Next != 3 || !slices.Equal(st.Live, []uint64{cs[0].id, cs[1].id}) {
		t.Fatalf("answered %v with %+v", ok, st)
	}
	if _, ok := r.ctl.FetchAnswer(r.at(), false); ok {
		t.Fatal("answered without its lease")
	}
	if _, ok := r.ctl.FetchAnswer(r.at(), true); ok {
		t.Fatal("answered with its lease regained before stepping under it")
	}
	r.sessStep()
	if _, ok := r.ctl.FetchAnswer(r.at(), true); !ok {
		t.Fatal("no answer after stepping under the regained lease")
	}
}

// A version waits for every node with a disk committed up; a node whose disk is committed down
// counts as holding it, with no heartbeat of its own.
func TestANodeMarkedDownCountsAsAcknowledging(t *testing.T) {
	r := newCtlRun(t)
	r.startSessions(1)
	for r.ctl.SessionTable().Version == 0 {
		r.tick(sec)
		r.hearAll()
		r.sessStep()
	}
	for n := range uint32(4) {
		nr := r.reports[n]
		nr.Sessions = 1
		r.heartbeat(&nr)
	}
	r.tick(sec)
	r.sessStep()
	if r.ctl.SessionTable().Acked != 0 {
		t.Fatal("acknowledged with node 4 behind and its disk up")
	}
	r.fail(5)
	for i := 0; r.ctl.SessionTable().Acked == 0; i++ {
		if i == 4 {
			t.Fatalf("not acknowledged with disk 5 %+v", r.disk(5))
		}
		r.sessStep()
	}
	if r.disk(5).Up || len(r.ctl.SessionTable().Sessions) != 0 {
		t.Fatalf("acknowledged with disk 5 %+v and table %+v", r.disk(5), r.ctl.SessionTable())
	}
}

// A disk's down mark that its PGs take several tables to commit, three rep3 pools of 8,192, commits
// in the disk record only with the table that marks its last PG: a fence its node has not
// acknowledged waits until then, since a PG still naming the disk live may order the fenced write.
func TestAFenceWaitsForTheTableThatMarksTheDisksLastPG(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	r.startSessions(1)
	in.Raw, in.Leased = r.raw, true
	for r.ctl.SessionTable().Version == 0 {
		r.tick(sec)
		r.hearAll()
		in.Raw = r.raw
		r.settle(in)
	}
	for n := range uint32(5) {
		nr := r.reports[n]
		nr.Sessions = uint64(min(n, 1))
		r.heartbeat(&nr)
	}
	r.fail(1)
	tables := 0
	for r.ctl.SessionTable().Acked == 0 {
		epoch := r.ctl.Table().Epoch
		if !r.settle(in) {
			t.Fatalf("not acknowledged with disk 1 %+v", r.disk(1))
		}
		if r.ctl.Table().Epoch != epoch {
			tables++
		}
		if r.ctl.SessionTable().Acked != 0 && names(r.ctl.Table(), 1, false) {
			t.Fatalf("acknowledged at table %d while a PG names disk 1 live", tables)
		}
		if names(r.ctl.Table(), 1, false) && !r.disk(1).Up {
			t.Fatalf("table %d commits disk 1 down while a PG names it live, acknowledged %d", tables, r.ctl.SessionTable().Acked)
		}
	}
	if tables < 2 || names(r.ctl.Table(), 1, false) {
		t.Fatalf("acknowledged after %d tables, disk 1 named live %v", tables, names(r.ctl.Table(), 1, false))
	}
}

// A detector restarted while a disk's down record is held for its last PG starts the disk down,
// so no later table marks the dead disk up again in a PG an earlier table marked it down in.
func TestADetectorRestartMidSequenceKeepsAHeldDiskDown(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	live := func() (n int) {
		for _, pt := range r.ctl.Table().Pools {
			for _, e := range pt.PGs {
				if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == 1 && m.Mark != chunkstore.MarkDown }) {
					n++
				}
			}
		}
		return n
	}
	r.fail(1)
	if !r.settle(in) {
		t.Fatal("no table after disk 1 failed")
	}
	if !r.disk(1).Up || live() == 0 {
		t.Fatalf("the first table was not cut: disk 1 up %v, live in %d PGs", r.disk(1).Up, live())
	}
	r.ctl.det = nil
	for prev := live(); prev > 0; {
		if !r.settle(in) {
			t.Fatalf("stopped with disk 1 live in %d PGs", prev)
		}
		if n := live(); n > prev {
			t.Fatalf("after the restart disk 1 went from live in %d PGs to %d", prev, n)
		} else {
			prev = n
		}
	}
	if r.disk(1).Up {
		t.Fatal("disk 1 still up in the record once no PG names it live")
	}
}

// A disk marked down is marked up again only once its node's heartbeat reports the current
// session-table version: a node holding an older one would order a fenced session's write it held.
func TestADownDiskIsMarkedUpOnlyOnceItsNodeHoldsTheCurrentTable(t *testing.T) {
	r := newCtlRun(t)
	r.startSessions(1)
	for r.ctl.SessionTable().Version == 0 {
		r.tick(sec)
		r.hearAll()
		r.sessStep()
	}
	r.fail(5)
	for i := 0; r.ctl.SessionTable().Acked == 0; i++ {
		if i == 4 {
			t.Fatalf("not acknowledged with disk 5 %+v", r.disk(5))
		}
		for n := range uint32(4) {
			nr := r.reports[n]
			nr.Sessions = 1
			r.heartbeat(&nr)
		}
		r.sessStep()
	}
	r.run(2 * chunkstore.SlowDiskWindow)
	r.sessStep()
	if r.disk(5).Up {
		t.Fatalf("disk 5 marked up while its node holds version %d of %d", r.reports[4].Sessions, r.ctl.SessionTable().Version)
	}
	nr := r.reports[4]
	nr.Sessions = 1
	r.heartbeat(&nr)
	r.run(2 * sec)
	r.sessStep()
	if !r.disk(5).Up {
		t.Fatal("disk 5 stayed down once its node held the current table")
	}
}

// A new leader answers no heartbeat before its leader lease starts, and from that start gives every
// live session a full count: dead_wait for one it has not measured, which includes one that sent it
// a single heartbeat, and session_lease times its bound once two heartbeats measured it.
func TestANewLeaderGivesEverySessionAFullLease(t *testing.T) {
	r := newCtlRun(t)
	cs := r.startSessions(3)
	for range 5 {
		r.tick(sec)
		for _, c := range cs {
			r.renew(c, r.now)
		}
		r.sessStep()
	}
	r.failover()
	for range 3 {
		r.tick(sec)
		var a SessionAnswer
		if r.ctl.Renew(r.at(), false, &SessionBeat{Session: cs[0].id, Request: 99, Sent: r.now}, &a) {
			t.Fatal("answered before its leader lease")
		}
		if r.settle(&ControlInputs{Raw: r.raw}) && r.ctl.SessionTable().Version != 0 {
			t.Fatal("fenced before its leader lease")
		}
	}
	r.tick(sec)
	start := r.now
	want := []core.Tick{start + 2*sec + SessionLease, start + sec + DeadWait, start + DeadWait}
	for r.now <= start+DeadWait+2*sec {
		r.sessStep()
		switch r.now - start {
		case sec:
			r.renew(cs[0], r.now)
			r.renew(cs[1], r.now)
		case 2 * sec:
			r.renew(cs[0], r.now)
		}
		for i, c := range cs {
			if r.fenced(c.id) != (r.now >= want[i]) {
				t.Fatalf("session %d fenced %v %v after the lease began", c.id, r.fenced(c.id), r.now-start)
			}
		}
		r.tick(sec)
	}
}

// The leader side of a client whose CLOCK_BOOTTIME runs 22.6% fast: the leader crashes 1 s after
// its last renewal of C, and a new leader whose own CLOCK_BOOTTIME runs 22.6% fast answers 8 s, or
// 5 s, after the crash. C renews with it from then and is never fenced; D, whose daemon died with
// the old leader, is fenced once dead_wait has passed on the new leader's raw clock as well, not
// sooner on its fast boot clock.
func TestAFastBootClockFencesNoSessionEarly(t *testing.T) {
	for _, gap := range []core.Tick{8 * sec, 5 * sec} {
		r := newCtlRun(t)
		cs := r.startSessions(2)
		c, d := cs[0], cs[1]
		for range 5 {
			r.tick(sec)
			r.renew(c, r.raw)
			r.renew(d, r.raw)
			r.sessStep()
		}
		r.tick(sec)
		r.failover()
		fast := func(dt core.Tick) { r.now, r.raw = r.now+dt*1226/1000, r.raw+dt }
		for range gap / sec {
			fast(sec)
			r.settle(&ControlInputs{Raw: r.raw})
		}
		start := r.raw
		for r.raw < start+DeadWait+3*sec {
			r.sessStep()
			r.renew(c, r.raw)
			if r.fenced(c.id) || r.fenced(d.id) != (r.raw-start >= DeadWait) {
				t.Fatalf("new leader %v after the crash: C fenced %v, D fenced %v, %v into its lease", gap, r.fenced(c.id), r.fenced(d.id), r.raw-start)
			}
			fast(sec)
		}
	}
}

// A leader whose inputs stop for more than stallAfter, or that resumes from a pause, restarts every
// session's count, which only delays a fence.
func TestAStallOrAResumeRestartsEveryCount(t *testing.T) {
	for _, resume := range []bool{false, true} {
		r := newCtlRun(t)
		c := r.startSessions(1)[0]
		for range 2 {
			r.tick(sec)
			r.renew(c, r.now)
		}
		for range 5 {
			r.tick(sec)
			r.sessStep()
		}
		if resume {
			r.tick(sec)
			r.ctl.OnEvent(&core.Context{Now: r.now, Raw: r.raw}, &core.Event{Kind: core.EvResumed}, nil)
		} else {
			r.tick(3 * sec)
		}
		from := r.now
		for r.now <= from+SessionLease+sec {
			r.sessStep()
			if r.fenced(c.id) != (r.now >= from+SessionLease) {
				t.Fatalf("resume %v: fenced %v %v after the restart", resume, r.fenced(c.id), r.now-from)
			}
			r.tick(sec)
		}
	}
}

// An eviction, an owner's unanswered recall or an operator's, only stops renewals: the client's
// heartbeats are answered without renewing it, and it is fenced once the lease of its last renewal
// runs out, never at once.
func TestAnEvictionOnlyStopsRenewals(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	if err := r.ctl.Evict(c.id + 1); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("evicting an unknown session: %v", err)
	}
	for range 2 {
		r.tick(sec)
		r.renew(c, r.now)
	}
	last := r.now
	if err := r.ctl.Evict(c.id); err != nil {
		t.Fatal(err)
	}
	for r.now <= last+SessionLease+sec {
		r.tick(sec)
		r.sessStep()
		want := SessionHeld
		if r.now >= last+SessionLease {
			want = SessionFenced
		}
		if r.fenced(c.id) != (want == SessionFenced) {
			t.Fatalf("fenced %v %v after the last renewal", r.fenced(c.id), r.now-last)
		}
		if st := r.renew(c, r.now); st != want {
			t.Fatalf("answer %d %v after the last renewal", st, r.now-last)
		}
	}
}

// A leader whose raw clock runs 5% fast over its clients' measures it from two heartbeats and
// fences 10.5 s after the last renewal; a heartbeat that echoes an answer older than the leader's
// last, as after a lost answer, leaves its session unmeasured again, fenced only after dead_wait.
func TestAFenceStretchesByTheMeasuredRate(t *testing.T) {
	r := newCtlRun(t)
	cs := r.startSessions(2)
	fast := func(d core.Tick) { r.now, r.raw = r.now+d, r.raw+d*105/100 }
	for range 3 {
		fast(sec)
		r.sessStep()
		r.renew(cs[0], r.now)
		r.renew(cs[1], r.now)
	}
	fast(sec)
	r.sessStep()
	r.renew(cs[0], r.now)
	lost := *cs[1]
	r.renew(cs[1], r.now)
	cs[1].answered, cs[1].arrived = lost.answered, lost.arrived
	last0 := r.now
	fast(sec)
	r.sessStep()
	r.renew(cs[1], r.now)
	last1 := r.now
	for r.now < last1+DeadWait+sec {
		fast(sec / 10)
		r.sessStep()
		if r.fenced(cs[0].id) != (r.now >= last0+SessionLease*105/100) || r.fenced(cs[1].id) != (r.now >= last1+DeadWait) {
			t.Fatalf("fenced %v and %v at %v and %v after their last renewals", r.fenced(cs[0].id), r.fenced(cs[1].id), r.now-last0, r.now-last1)
		}
	}
}

// A heartbeat the leader processes twice, as after a resend or a redelivery, or an older one
// arriving late, leaves the pair at the first answer to the highest request: a leader whose raw
// clock runs 5% fast still fences 10.5 s after the last renewal, where a pair from the later answer
// would bound its rate below 1 and fence after 10 s.
func TestARepeatedHeartbeatIsMeasuredFromItsFirstAnswer(t *testing.T) {
	for _, late := range []bool{false, true} {
		r := newCtlRun(t)
		c := r.startSessions(1)[0]
		fast := func(d core.Tick) { r.now, r.raw = r.now+d, r.raw+d*105/100 }
		fast(sec)
		r.sessStep()
		first := *c
		r.renew(c, r.now)
		second := *c
		r.renew(c, r.now)
		after := *c
		fast(sec / 2)
		*c = second
		if late {
			*c = first
		}
		r.renew(c, r.now)
		*c = after
		fast(sec / 2)
		r.renew(c, r.now)
		last := r.now
		for r.now < last+DeadWait {
			fast(sec / 10)
			r.sessStep()
			if r.fenced(c.id) != (r.now >= last+SessionLease*105/100) {
				t.Fatalf("late %v: fenced %v %v after the last renewal", late, r.fenced(c.id), r.now-last)
			}
		}
	}
}

// A measured bound stretches the lease, but never past dead_wait: only a client that stood still
// between an answer and its next heartbeat measures more than dead_wait assumes.
func TestAStretchLiesBetweenTheLeaseAndDeadWait(t *testing.T) {
	for _, c := range []struct{ dl, dc, want core.Tick }{
		{sec, 2 * sec, SessionLease},
		{sec * 105 / 100, sec, SessionLease * 105 / 100},
		{sec + 1, sec, SessionLease + SessionLease/sec},
		{30 * sec, sec, DeadWait},
		{1 << 62, 1, DeadWait},
	} {
		if got := stretch(c.dl, c.dc); got != c.want {
			t.Errorf("stretch(%v, %v) = %v, want %v", c.dl, c.dc, got, c.want)
		}
	}
}

// A start sent again after its answer was lost, to the same leader and then to a new one, is
// answered with the session it started, and no other session starts; another request of the same
// node starts another session.
func TestAStartSentAgainMakesOneSession(t *testing.T) {
	r := newCtlRun(t)
	const req = 7<<32 | 1
	r.ctl.StartSession(3, req)
	first := slices.Clone(r.sessStep().Started)
	if len(first) != 1 {
		t.Fatalf("started %+v", first)
	}
	next := r.ctl.SessionTable().Next
	again := func() {
		r.ctl.StartSession(3, req)
		r.settle(&ControlInputs{Raw: r.raw, Leased: true})
		if !slices.Equal(r.started, first) || r.ctl.SessionTable().Next != next {
			t.Fatalf("sent again: answered %+v, next ID %d; first %+v, next %d", r.started, r.ctl.SessionTable().Next, first, next)
		}
	}
	again()
	r.failover()
	r.sessStep()
	again()
	r.ctl.StartSession(3, req+1)
	if s := r.sessStep().Started; len(s) != 1 || s[0].ID != next {
		t.Fatalf("another request started %+v", s)
	}
}

// Two daemons started one after the other on a node draw their start requests independently, so the
// second's start makes a session of its own while the first's is live, even from two seeds whose
// first 32 bits drawn match.
func TestARestartedDaemonsStartMakesItsOwnSession(t *testing.T) {
	r := newCtlRun(t)
	var ids []uint64
	for _, seed := range []uint64{22030, 69736} {
		req, _ := NewSessionClient(ClientLease, 3, 1<<32, core.NewRand(seed)).Starting()
		r.ctl.StartSession(3, req)
		for _, s := range r.sessStep().Started {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("started %v", ids)
	}
}

// A start sent again once its session is fenced, by a client that stood still past the fence,
// makes a new session, though the fenced one stays in the table until its version is acknowledged.
func TestAStartSentAgainAfterItsFenceMakesANewSession(t *testing.T) {
	r := newCtlRun(t)
	const req = 7<<32 | 1
	r.ctl.StartSession(3, req)
	first := r.sessStep().Started[0].ID
	for !r.fenced(first) {
		r.tick(sec)
		if r.now > 2*DeadWait {
			t.Fatal("never fenced")
		}
		r.sessStep()
	}
	r.ctl.StartSession(3, req)
	if s := r.sessStep().Started; len(s) != 1 || s[0].ID == first || len(r.started) != 0 {
		t.Fatalf("started %+v, answered %+v from the table, after session %d was fenced", s, r.started, first)
	}
	if _, ok := slices.BinarySearchFunc(r.ctl.SessionTable().Sessions, first, cmpSession); !ok {
		t.Fatal("the fenced session left the table before its version was acknowledged")
	}
}

const (
	invSessionLease = "no session is fenced while its client's own lease still runs"
	invSessionReads = "a new leader reads the session table back as committed"
	invSessionIDs   = "no session ID is given twice"
	invSessionAcks  = "a version is acknowledged only once every node with a disk up holds it"
	invOneHolder    = "at most one lock holder"
	invLockOrder    = "a lock reaches its next holder only once every node with a disk up holds its old holder's fence"
	invLocksFree    = "a dead client's locks are free in time"
	invNoTrip       = "the step check never trips for a client that never stood still"
	invOneStart     = "a start sent again makes one session"
)

// sessClock is a node's two clocks in the session run: from each segment's real time on, they read
// its readings plus the real time since times its rates.
type sessClock struct{ segs []clockSeg }

type clockSeg struct {
	from, boot, raw core.Tick
	bootPPM, rawPPM uint64
}

func (c *sessClock) at(t core.Tick) lease.Time {
	i := len(c.segs) - 1
	for c.segs[i].from > t {
		i--
	}
	s := &c.segs[i]
	d := uint64(t - s.from)
	return lease.Time{Boot: s.boot + core.Tick(d*s.bootPPM/lease.PPM), Raw: s.raw + core.Tick(d*s.rawPPM/lease.PPM)}
}

// set runs the clocks at new rates from real time t on, 0 for stood still.
func (c *sessClock) set(t core.Tick, bootPPM, rawPPM uint64) {
	lt := c.at(t)
	c.segs = append(c.segs, clockSeg{from: t, boot: lt.Boot, raw: lt.Raw, bootPPM: bootPPM, rawPPM: rawPPM})
}

func (c *sessClock) rates() (uint64, uint64) { s := c.segs[len(c.segs)-1]; return s.bootPPM, s.rawPPM }

// clientLease is a client's lease settings with no Resume: the run draws no suspend that delivers
// no Resumed, and the leader's rules must hold without the second a client leaves for one.
var clientLease = func() lease.Config { c := ClientLease; c.Resume = 0; return c }()

// runClient is a client daemon in the session run: its clocks and session client, the
// control-plane node it renews with and when it learns the leader, when it next sends its start,
// whether it died, until when its VM stands still and whether it ever did, when its session
// started and when it died, and the lock mode it was granted under session lockSess.
type runClient struct {
	clk               sessClock
	sc                *SessionClient
	to                int
	learn, startAt    core.Tick
	dead, stood       bool
	stopTo            core.Tick
	startedAt, diedAt core.Tick
	mode              byte
	lockSess          uint64
}

// sessMsg is a heartbeat to control-plane node, or the answer from node's run, arriving at at.
type sessMsg struct {
	at     core.Tick
	client int
	node   int
	run    uint64
	reply  bool
	beat   SessionBeat
	ans    SessionAnswer
}

// No session is fenced while its client's own lease, counted by lease.Holder on clocks at their own
// rates, still runs: through failovers, deposed leaders answering until their leases end, stalls,
// lost and delayed messages, evictions and daemons that die. Every new leader reads the table back
// as committed, no ID is given twice, and a dead daemon's session is fenced and acknowledged.
func TestNoSessionIsFencedWhileItsClientsLeaseRuns(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := sessionRun(t, seed, sessionPlants{}, clientPlants{}, ""); err != nil {
			t.Fatal(err)
		}
	})
}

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

// Each planted leader-side bug of the sessions model fences a session whose client's lease runs:
// in one of the first n seeds of the seeded run, and every time in the fast new leader's scenario
// that exposes it. A leader lease that starts no count over shows in the scenario when the new
// leader steps 10 s before its lease starts, so its count of C started before C's last renewal.
func TestPlantedSessionBugsFenceEarly(t *testing.T) {
	for _, p := range []struct {
		name string
		n    uint64
		pl   sessionPlants
	}{
		{"session_lease for an unmeasured session", 190, sessionPlants{deadWaitLease: true}},
		{"session_lease on the leader's own clock", 190, sessionPlants{countOnOwnClock: true}},
		{"an eviction fenced at once", 10, sessionPlants{evictAtOnce: true}},
		{"no full lease after a failover", 130, sessionPlants{noFullLease: true}},
		{"renewals answered without the leader lease", 55, sessionPlants{answerWithoutLease: true}},
	} {
		if !breaksWithin(t, p.n, p.pl, clientPlants{}, invSessionLease) {
			t.Errorf("%s: %d seeds fenced no session early", p.name, p.n)
		}
	}
	for _, p := range []struct {
		name              string
		measured, deposed bool
		before            core.Tick
		pl                sessionPlants
	}{
		{"session_lease for an unmeasured session", false, false, 0, sessionPlants{deadWaitLease: true}},
		{"session_lease on the leader's own clock", true, false, 0, sessionPlants{countOnOwnClock: true}},
		{"renewals answered without the leader lease", true, true, 0, sessionPlants{answerWithoutLease: true}},
		{"no full lease after a failover", false, false, 10 * sec, sessionPlants{noFullLease: true}},
	} {
		if err := fastLeaderRun(t, p.measured, p.deposed, 0, p.before, p.pl); err == nil || !strings.Contains(err.Error(), invSessionLease) {
			t.Errorf("%s, fast new leader: %v", p.name, err)
		}
	}
}

// Each planted lock bug of the sessions model breaks its lock invariant in one of the first n
// seeds of the seeded run: a lock freed when its holder's fence commits, or acknowledged by the
// nodes this leader heard from alone, reaches its next holder before a node with a disk up holds the fence; an
// eviction fenced at once lets two clients act on one lock; an acknowledgement that waits for
// every disk marked down to come back keeps a dead client's locks past their bound; a disk marked
// up while its node holds an older table (36 of 500) leaves a version acknowledged without it.
func TestPlantedLockBugsBreakTheLockInvariants(t *testing.T) {
	for _, p := range []struct {
		name string
		n    uint64
		pl   sessionPlants
		inv  string
	}{
		{"an eviction fenced at once", 22, sessionPlants{evictAtOnce: true}, invOneHolder},
		{"a lock freed when its fence commits", 10, sessionPlants{releaseOnCommit: true}, invLockOrder},
		{"a fence acknowledged by the nodes heard from", 72, sessionPlants{ackReachableOnly: true}, invLockOrder},
		{"an acknowledgement waiting for down disks", 10, sessionPlants{ackWaitsDown: true}, invLocksFree},
		{"a disk marked up with an older table", 70, sessionPlants{upWithOldTable: true}, invSessionAcks},
	} {
		if !breaksWithin(t, p.n, p.pl, clientPlants{}, p.inv) {
			t.Errorf("%s: %d seeds broke no %q", p.name, p.n, p.inv)
		}
	}
}

// Each planted client-side bug of the sessions model breaks its invariant in one of the first n
// seeds of the seeded run: a lease counted from an answer's arrival outlasts the leader's count
// after a delayed answer (10 of 500 seeds), and one kept across Resumed after the client's VM stood
// still (72 of 500); the step check at 1 + lease_drift / 2 trips on a leader more than 0.5% fast
// (437 of 500), and one rate window across a leader node's runs on a run at another rate (48 of
// 500). A lease that does not end lease_drift early breaks "no session is fenced while its
// client's own lease still runs" only in the drift scenario. In the seeded run the leader's rate
// bound, taken over one heartbeat, overshoots by the run's round trips of tens of milliseconds,
// more than a rise within the headroom; and the plant's margin, less lease_drift, is also its step
// check's, so a rise there can trip it (5 of 200 seeds), which ends the lease, safely, before the
// leader's count.
func TestPlantedClientSessionBugs(t *testing.T) {
	for _, p := range []struct {
		name string
		n    uint64
		cp   clientPlants
		inv  string
	}{
		{"a lease counted from the answer", 250, clientPlants{countFromReply: true}, invSessionLease},
		{"leases kept across Resumed", 35, clientPlants{ignoreResumed: true}, invSessionLease},
		{"the step check at 1 + lease_drift / 2", 3, clientPlants{fixedStepCheck: true}, invNoTrip},
		{"one rate window per leader node", 52, clientPlants{windowPerNode: true}, invNoTrip},
	} {
		if !breaksWithin(t, p.n, sessionPlants{}, p.cp, p.inv) {
			t.Errorf("%s: %d seeds broke no %q", p.name, p.n, p.inv)
		}
	}
	if err := driftRun(t, clientPlants{}); err != nil {
		t.Errorf("unplanted drift scenario: %v", err)
	}
	if err := driftRun(t, clientPlants{noDrift: true}); err == nil || !strings.Contains(err.Error(), invSessionLease) {
		t.Errorf("a lease that does not end lease_drift early, drift scenario: %v", err)
	}
}

// driftRun renews client C's session over a network with no delay, its clocks at the leader's
// rate, so that the leader's bound is exact; 15 s in, right after a renewal, the leader's clocks
// rise 0.45%, within the headroom lease_drift leaves, and C dies. The leader steps every 10 ms. The
// run fails if C is fenced while its lease runs, or is not fenced within 25 s.
func driftRun(t *testing.T, cp clientPlants) error {
	const step = core.Tick(10_000)
	r := newCtlRun(t)
	sc := NewSessionClient(clientLease, 0, 1<<32, core.NewRand(1))
	sc.plant = cp
	sc.over()
	req, _ := sc.Starting()
	r.ctl.StartSession(0, req)
	for _, s := range r.sessStep().Started {
		sc.Started(s.Request, s.ID)
	}
	r.sessStep()
	id, g := sc.Session(), core.NodeID{Node: 100}
	var now core.Tick
	ct := func() lease.Time { return lease.Time{Boot: sec + now, Raw: sec + now} }
	rate, dead := uint64(lease.PPM), false
	for now = step; now < 40*sec; now += step {
		d := core.Tick(uint64(step) * rate / lease.PPM)
		r.now, r.raw = r.now+d, r.raw+d
		r.sessStep()
		var b SessionBeat
		if !dead && sc.Beat(g, ct(), &b) {
			var a SessionAnswer
			if r.ctl.Renew(r.at(), true, &b, &a) {
				sc.Answer(g, 1, &a, ct())
			}
			if now >= 15*sec {
				rate, dead = lease.PPM+4_500, true
			}
		}
		if r.fenced(id) {
			if sc.Leased(ct()) {
				return fmt.Errorf("%s: session %d fenced at %v", invSessionLease, id, now)
			}
			return nil
		}
	}
	return fmt.Errorf("session %d never fenced", id)
}

// A session Txn without its check of the table's head, built by a new leader's machine that read
// the table before the old leader's last start applied, gives a session ID twice in one of the
// first 6 seeds of the seeded run; 475 of 500 seeds do.
func TestASessionTxnWithoutItsHeadCheckGivesAnIDTwice(t *testing.T) {
	if !breaksWithin(t, 6, sessionPlants{noHeadCheck: true}, clientPlants{}, invSessionIDs) {
		t.Error("6 seeds gave no session ID twice")
	}
}

// A new leader's machine can read its table before the old leader's last start applies there, as
// a Raft leader's applied state can lag what the old leader committed. Until its first Txn fails
// and reloads, its Holding must count the session it has not seen as holding its locks: the
// session's daemon already has its ID and may have locked.
func TestAMachineThatHasNotSeenASessionStartCountsItHolding(t *testing.T) {
	r := newCtlRun(t)
	stale := r.load(r.l)
	cs := r.startSessions(1)
	if !stale.Holding(cs[0].id) {
		t.Errorf("a machine whose table lags frees session %d's locks", cs[0].id)
	}
}

func TestAMachineThatHasNotSeenASessionStartDoesNotFenceIt(t *testing.T) {
	r := newCtlRun(t)
	stale := r.load(r.l)
	cs := r.startSessions(1)
	var out ControlOutput
	if err := stale.Step(&ControlInputs{Raw: r.raw, Leased: true}, 1, &out); err != nil {
		t.Fatal(err)
	}
	var a SessionAnswer
	if stale.Renew(r.at(), true, &SessionBeat{Session: cs[0].id, Request: 1, Sent: r.raw}, &a) {
		t.Errorf("a machine whose table lags answers session %d with %v", cs[0].id, a.Status)
	}
}

// A new leader's machine whose table lags a start answers no fetch until a Txn of its own commits,
// since the node would refuse the live session's writes; its first session turn proposes one, so
// an idle leader answers too.
func TestAMachineThatHasNotSeenASessionStartAnswersNoFetch(t *testing.T) {
	r := newCtlRun(t)
	stale := r.load(r.l)
	cs := r.startSessions(1)
	var out ControlOutput
	if err := stale.Step(&ControlInputs{Raw: r.raw, Leased: true}, 1, &out); err != nil {
		t.Fatal(err)
	}
	if st, ok := stale.FetchAnswer(r.at(), true); ok {
		t.Fatalf("a machine whose table lags answers a fetch with %+v, session %d live", st, cs[0].id)
	}
	r.ctl = r.load(r.l)
	r.sessStep()
	if st, ok := r.ctl.FetchAnswer(r.at(), true); !ok || st.Next != cs[0].id+1 {
		t.Fatalf("an idle leader's machine answers %v with %+v", ok, st)
	}
}

// breaksWithin reports whether the seeded run with pl, checking inv alone, breaks inv in one of the
// first n seeds. A test's n is about 5 / the plant's rate over 500 seeds, so a change that re-rolls
// the draws fails it less than 1% of the time.
func breaksWithin(t *testing.T, n uint64, pl sessionPlants, cp clientPlants, inv string) bool {
	for seed := range n {
		if err := sessionRun(t, seed, pl, cp, inv); err != nil && strings.Contains(err.Error(), inv) {
			return true
		}
	}
	return false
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

func sessionRun(t *testing.T, seed uint64, pl sessionPlants, cp clientPlants, only string) error {
	const step = core.Tick(10_000)
	const faultsEnd, end = 90 * sec, 140 * sec
	rng := rand.New(rand.NewPCG(seed, 7))
	lag := rand.New(rand.NewPCG(seed, 8))
	part := rand.New(rand.NewPCG(seed, 9))
	lk := rand.New(rand.NewPCG(seed, 10))
	fly := rand.New(rand.NewPCG(seed, 11))
	cf := rand.New(rand.NewPCG(seed, 12))
	ticks := func(n int) core.Tick { return core.Tick(rng.IntN(n+1)) * step }
	rates := func(rng *rand.Rand) (uint64, uint64) {
		raw := 900_000 + rng.Uint64N(200_001)
		boot := raw
		if rng.IntN(4) == 0 {
			boot = raw * (774_000 + rng.Uint64N(452_001)) / lease.PPM
		}
		return boot, raw
	}
	clock := func() sessClock {
		off := ticks(100)
		boot, raw := rates(rng)
		return sessClock{segs: []clockSeg{{boot: off, raw: off, bootPPM: boot, rawPPM: raw}}}
	}
	cfg := clientLease
	gid := func(n int) core.NodeID { return core.NodeID{Node: 100 + uint32(n)} }

	r := newCtlRun(t)
	r.ctl.plant = pl
	nodes := []sessClock{clock(), clock(), clock()}
	runs := []uint64{1, 1, 1}
	var now core.Tick
	setNow := func() lease.Time {
		lt := nodes[r.l].at(now)
		r.now, r.raw = lt.Boot, lt.Raw
		return lt
	}
	var leaseFrom, stallTo core.Tick
	var old *Control
	oldNode, oldTo := -1, core.Tick(0)

	rose := make([]bool, len(nodes))
	clients := make([]*runClient, 4)
	for i := range clients {
		sc := NewSessionClient(cfg, uint32(i), 1<<32, core.NewRand(uint64(i+1)))
		sc.plant = cp
		sc.over()
		clients[i] = &runClient{clk: clock(), sc: sc}
		// Half the clients run on a control-plane node's hardware, their raw clocks within 100 ppm of its.
		if cf.IntN(2) == 0 {
			seg := &clients[i].clk.segs[0]
			seg.rawPPM = nodes[cf.IntN(len(nodes))].segs[0].rawPPM + cf.Uint64N(201) - 100
			seg.bootPPM = seg.rawPPM
		}
		req, _ := sc.Starting()
		r.ctl.StartSession(uint32(i), req)
	}
	type startReq struct {
		node    uint32
		request uint64
	}
	given := map[uint64]startReq{}
	startedAs := map[startReq]uint64{}
	fences := map[uint64]uint64{}
	var dup uint64
	var twice, trip error
	dirty := false
	take := func(started []SessionStart) {
		for _, s := range started {
			k := startReq{s.Node, s.Request}
			if g, ok := given[s.ID]; ok && g != k {
				dup = s.ID
			}
			given[s.ID] = k
			if id, ok := startedAs[k]; ok && id != s.ID && fences[id] == 0 && twice == nil {
				twice = fmt.Errorf("start %+v made session %d while %d is live", k, s.ID, id)
			}
			startedAs[k] = s.ID
			if int(s.Node) >= len(clients) || cf.IntN(4) == 0 {
				continue
			}
			if c := clients[s.Node]; c.sc.Started(s.Request, s.ID) {
				c.startedAt = now
			}
		}
	}
	commit := func(in *ControlInputs) {
		in.Now = r.now
		proposed := r.propose(in)
		take(r.started)
		if !proposed {
			return
		}
		a := r.answer()
		if a.Err != nil {
			t.Fatalf("the commit answered %+v", a)
		}
		r.c.agree()
		dirty = true
		take(r.out.Started)
		for _, e := range r.ctl.SessionTable().Sessions {
			if e.Fenced != 0 {
				fences[e.ID] = e.Fenced
			}
		}
	}
	setNow()
	commit(&ControlInputs{Raw: r.raw, Leased: true})
	for _, c := range clients {
		if c.sc.Session() == 0 {
			req, _ := c.sc.Starting()
			c.sc.Started(req, startedAs[startReq{c.sc.node, req}])
		}
	}
	if slices.ContainsFunc(clients, func(c *runClient) bool { return c.sc.Session() == 0 }) {
		t.Fatal("the first step started no session")
	}
	stopped := func(c *runClient) bool { return now < c.stopTo }

	var inv sim.Invariants
	inv.Register(invSessionLease, func() error {
		for i, c := range clients {
			if id := c.sc.Session(); fences[id] != 0 && !stopped(c) && c.sc.Leased(c.clk.at(now)) {
				return fmt.Errorf("client %d's session %d is fenced while its lease runs, at %v", i, id, now)
			}
		}
		return nil
	})
	inv.Register(invSessionReads, func() error {
		if !dirty {
			return nil
		}
		dirty = false
		rd, err := NewControl(r.c.n[r.l].s.State(), 0)
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		got, want := rd.SessionTable(), r.ctl.SessionTable()
		if got.Version != want.Version || got.Acked != want.Acked || got.Next != want.Next || !slices.Equal(got.Sessions, want.Sessions) {
			return fmt.Errorf("read back %+v, committed %+v", got, want)
		}
		return nil
	})
	inv.Register(invSessionIDs, func() error {
		if dup != 0 {
			return fmt.Errorf("session ID %d given twice", dup)
		}
		return nil
	})
	inv.Register(invOneStart, func() error { return twice })
	inv.Register(invNoTrip, func() error { return trip })
	var held [5]chunkstore.SessionTable
	disks := r.ctl.Disks()
	behind := func(d DiskEntry, v uint64) bool { return d.Up && held[d.Node].Version < v }
	inv.Register(invSessionAcks, func() error {
		acked := r.ctl.SessionTable().Acked
		for _, d := range disks {
			if behind(d, acked) {
				return fmt.Errorf("version %d acknowledged while node %d holds %d", acked, d.Node, held[d.Node].Version)
			}
		}
		return nil
	})

	leased := func(c *runClient) bool { return c.sc.Leased(c.clk.at(now)) }
	holds := func(c *runClient) bool {
		return c.mode != 0 && c.lockSess == c.sc.Session() && c.lockSess != 0 && !c.dead && !stopped(c)
	}
	inv.Register(invOneHolder, func() error {
		var ex, all int
		for _, c := range clients {
			if holds(c) && leased(c) {
				all++
				if c.mode == LockExclusive {
					ex++
				}
			}
		}
		if ex > 0 && all > 1 {
			return fmt.Errorf("%d clients act on the lock, %d of them exclusive, at %v", all, ex, now)
		}
		return nil
	})
	var misordered error
	inv.Register(invLockOrder, func() error { return misordered })
	owed := map[uint64]core.Tick{}
	var late error
	inv.Register(invLocksFree, func() error { return late })

	// The lock's owner, a shard holding the inode's lock keys, frees a key whose session is not
	// Holding in the committed table, and grants nothing to a session fenced there.
	own := newFS(t)
	const lockInode = RootInode
	lockOp := func(c *runClient, mode byte) {
		id := c.sc.Session()
		if mode == 0 {
			own.ok(own.f.Unlock(lockInode, c.mode, id))
			c.mode = 0
			return
		}
		var keys []Holder
		for _, kv := range (&fsWork{h: own}).scan(lockInode, InodeLock) {
			var k Key
			if err := DecodeKey(kv.Key, &k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, Holder{k.Mode, k.Session, r.ctl.Holding(k.Session)})
		}
		err := own.f.Lock(lockInode, mode, id, keys)
		if errors.Is(err, ErrLocked) {
			return
		}
		own.ok(err)
		for _, k := range keys {
			if k.Live || k.Session == id || mode == LockShared && k.Mode != LockExclusive {
				continue
			}
			for _, d := range disks {
				if d.Up && !held[d.Node].Fenced(k.Session) && misordered == nil {
					misordered = fmt.Errorf("session %d's lock went to session %d while node %d holds version %d of its fence %d, table %+v, at %v", k.Session, id, d.Node, held[d.Node].Version, fences[k.Session], r.ctl.SessionTable(), now)
				}
			}
		}
		c.mode, c.lockSess = mode, id
	}
	if only != "" {
		inv.Only(only)
	}

	nextFail := 5*sec + ticks(2000)
	deaths := 0
	cut, cutAt, cutTo := -1, core.Tick(0), core.Tick(0)
	var msgs, due []sessMsg
	for now = step; now < end; now += step {
		faults := now < faultsEnd
		if old != nil && now >= oldTo+25*sec {
			old, oldNode = nil, -1
		}
		if faults && now >= nextFail && old == nil && now >= leaseFrom && now >= stallTo {
			nextFail = now + 3*sec + ticks(1200)
			oldTo = now
			if rng.IntN(2) == 0 {
				runs[r.l]++
				rose[r.l] = false
				if cf.IntN(2) == 0 {
					boot, raw := rates(cf)
					nodes[r.l].set(now, boot, raw)
				}
			} else {
				old, oldNode, oldTo = r.ctl, r.l, now+ticks(300)
			}
			// Half the time the old leader's last Txn, a session start for a client that then
			// dies, applies after the new leader's machine read the table, and the new machine's
			// first step, before it answers anything, starts a session too: its Txn must fail its
			// check of the table's head, not give the same ID twice.
			var stale *Control
			if fly.IntN(2) == 0 {
				stale = r.load(r.l)
				stale.plant = pl
				r.ctl.StartSession(uint32(len(clients)), 1<<40|uint64(now))
				commit(&ControlInputs{Raw: r.raw, Leased: now >= leaseFrom})
			}
			r.failover()
			r.ctl.plant = pl
			if stale != nil {
				stale.issuer.Term = r.c.n[r.l].s.Raft().Term()
				r.ctl = stale
				r.ctl.StartSession(uint32(len(clients)), 1<<41|uint64(now))
				setNow()
				commit(&ControlInputs{Raw: r.raw, Leased: true})
			}
			leaseFrom = oldTo + ticks(100)
			for _, c := range clients {
				c.learn, c.startAt = now+ticks(1500), 0
			}
		}
		if faults && now >= stallTo && rng.IntN(3000) == 0 {
			stallTo = now + 250*step + ticks(250)
		}
		if faults && deaths < 2 && rng.IntN(4000) == 0 {
			if c := clients[rng.IntN(len(clients))]; !c.dead {
				c.dead, c.diedAt = true, now
			}
			deaths++
		}
		if cut >= 0 && now >= cutTo {
			cut = -1
		}
		if faults && cut < 0 && part.IntN(2000) == 0 {
			cut, cutAt, cutTo = part.IntN(5), now, now+2*sec+core.Tick(part.IntN(26))*sec
		}
		if faults && rng.IntN(300) == 0 {
			_ = r.ctl.Evict(clients[rng.IntN(len(clients))].sc.Session())
		}
		// A client's VM stands still with every clock frozen, and resumes; a control-plane node's
		// rate rises within the headroom a margin leaves, once a run.
		if faults && cf.IntN(6000) == 0 {
			if c := clients[cf.IntN(len(clients))]; !c.dead && !stopped(c) {
				c.stopTo, c.stood = now+sec+core.Tick(cf.IntN(2500))*step, true
				c.clk.set(now, 0, 0)
			}
		}
		for _, c := range clients {
			if c.stopTo == now {
				s := c.clk.segs[len(c.clk.segs)-2]
				c.clk.set(now, s.bootPPM, s.rawPPM)
				c.sc.Resumed()
			}
		}
		if n := cf.IntN(3); faults && !rose[n] && cf.IntN(3000) == 0 {
			boot, raw := nodes[n].rates()
			up := lease.PPM + cf.Uint64N(4_501)
			nodes[n].set(now, boot*up/lease.PPM, raw*up/lease.PPM)
			rose[n] = true
		}
		stalled := now < stallTo

		due, msgs = append(due[:0], msgs...), msgs[:0]
		for _, m := range due {
			if m.at > now || !m.reply && m.node == r.l && stalled {
				msgs = append(msgs, m)
				continue
			}
			c := clients[m.client]
			if m.reply {
				switch {
				case c.dead:
				case stopped(c):
					msgs = append(msgs, m)
				case c.sc.Answer(gid(m.node), m.run, &m.ans, c.clk.at(now)) && !c.stood && trip == nil:
					trip = fmt.Errorf("client %d's grant from node %d run %d tripped the step check at %v", m.client, m.node, m.run, now)
				}
				continue
			}
			var a SessionAnswer
			ok := false
			switch m.node {
			case r.l:
				ok = r.ctl.Renew(setNow(), now >= leaseFrom, &m.beat, &a)
			case oldNode:
				ok = old.Renew(nodes[oldNode].at(now), now < oldTo, &m.beat, &a)
			}
			if ok && rng.IntN(20) != 0 {
				d := ticks(3)
				if cf.IntN(10) == 0 {
					d = core.Tick(1+cf.IntN(100)) * step
				}
				msgs = append(msgs, sessMsg{at: now + d, client: m.client, node: m.node, run: runs[m.node], reply: true, ans: a})
			}
		}

		for i, c := range clients {
			if c.dead || stopped(c) {
				continue
			}
			if req, ok := c.sc.Starting(); ok {
				if !stalled && now >= c.startAt {
					r.ctl.StartSession(uint32(i), req)
					c.startAt = now + sec
				}
				continue
			}
			if now >= c.learn {
				c.to = r.l
			}
			var b SessionBeat
			if !c.sc.Beat(gid(c.to), c.clk.at(now), &b) {
				continue
			}
			if rng.IntN(20) != 0 {
				msgs = append(msgs, sessMsg{at: now + ticks(3), client: i, node: c.to, beat: b})
			}
		}
		for _, c := range clients {
			if c.dead || stopped(c) || c.sc.Session() == 0 || lk.IntN(150) != 0 {
				continue
			}
			if c.lockSess != c.sc.Session() {
				c.mode = 0
			}
			m := LockShared + byte(lk.IntN(2))
			switch {
			case c.mode == 0:
				lockOp(c, m)
			case lk.IntN(6) == 0:
				lockOp(c, 0)
			case m != c.mode:
				lockOp(c, m)
			}
		}

		if !stalled && now%(sec/10) == 0 {
			setNow()
			if now%sec == 0 {
				for n := range uint32(5) {
					if int(n) == cut {
						continue
					}
					if !faults || lag.IntN(3) == 0 {
						held[n] = r.ctl.SessionTable().Storage()
					}
					r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n)}}, Sessions: held[n].Version})
					r.beat(n, 0, false)
				}
				r.event(0, nil)
			}
			commit(&ControlInputs{Raw: r.raw, Leased: now >= leaseFrom})
		}

		// A fenced session leaves the table within a heartbeat interval of the moment every node
		// with a disk up holds its fence, not counting time in which the leader lacks its lease, a
		// node it hears from lags the table (the model's Urgent takes no time for that), or a cut-off
		// node's disk is not yet due its down mark: node_down_after on the leader's boot clock from
		// the last of the cut's start, the lease start or a stall's end, plus 3 s: two of the run's
		// once-a-second detector events (a new leader's first, then the check that marks the disk
		// down) on a boot clock up to 35% fast.
		// A dead client's session is fenced within dead_wait, the longest wait, on the leader's
		// clocks from its death, its start, the leader's lease start or a stall's end, whichever is
		// last.
		tbl := r.ctl.SessionTable()
		disks = r.ctl.Disks()
		countable := now >= leaseFrom && !stalled
		silent := nodes[r.l].at(now).Boot-nodes[r.l].at(max(cutAt, leaseFrom, stallTo)).Boot < chunkstore.NodeDownAfter+3*sec
		for _, d := range disks {
			if int(d.Node) == cut {
				countable = countable && !(d.Up && silent)
			} else {
				countable = countable && !(d.Up && held[d.Node].Version < tbl.Version)
			}
		}
		for _, e := range tbl.Sessions {
			if e.Fenced != 0 && countable {
				if owed[e.ID] += step; owed[e.ID] > sec+sec/5 && late == nil {
					late = fmt.Errorf("session %d fenced in version %d is still in the table %+v at %v", e.ID, e.Fenced, tbl, now)
				}
			}
		}
		for i, c := range clients {
			if !c.dead || c.sc.Session() == 0 || r.fenced(c.sc.Session()) || now < leaseFrom || stalled {
				continue
			}
			a, b := nodes[r.l].at(max(c.diedAt, c.startedAt, leaseFrom, stallTo)), nodes[r.l].at(now)
			if min(b.Boot-a.Boot, b.Raw-a.Raw) > DeadWait+sec/4 && late == nil {
				late = fmt.Errorf("dead client %d's session %d is not fenced at %v", i, c.sc.Session(), now)
			}
		}
		if err := inv.Check(); err != nil {
			return fmt.Errorf("seed %d: %w", seed, err)
		}
	}
	s := r.ctl.SessionTable()
	for i, c := range clients {
		if c.dead && slices.ContainsFunc(s.Sessions, func(e SessionEntry) bool { return e.ID == c.sc.Session() }) {
			return fmt.Errorf("seed %d: dead client %d's session %d is still in the table %+v", seed, i, c.sc.Session(), s)
		}
	}
	if s.Acked != s.Version {
		return fmt.Errorf("seed %d: version %d never acknowledged, %d is", seed, s.Version, s.Acked)
	}
	return nil
}

func TestClientLeaseHeartbeatIsTheDiffs(t *testing.T) {
	if got := time.Duration(ClientLease.Heartbeat) * time.Microsecond; got != collector.SessionHeartbeat {
		t.Fatalf("a session renews every %v; rock-solid facts --diff counts %v", got, collector.SessionHeartbeat)
	}
}

// A late answer to a heartbeat of an earlier start of the daemon, renewal or fence, answers no
// heartbeat of the next: each start numbers its heartbeats from the base its node's start draws.
func TestAnEarlierStartsSessionAnswerAnswersNoBeatOfTheNext(t *testing.T) {
	r := newCtlRun(t)
	g, at := core.NodeID{Node: 100}, lease.Time{Boot: sec, Raw: sec}
	var beats [2]SessionBeat
	var scs [2]*SessionClient
	for i := range scs {
		sc := NewSessionClient(ClientLease, 3, uint64(i+1)<<32, core.NewRand(uint64(i+1)))
		req, _ := sc.Starting()
		r.ctl.StartSession(3, req)
		for _, s := range r.sessStep().Started {
			sc.Started(s.Request, s.ID)
		}
		if !sc.Beat(g, at, &beats[i]) {
			t.Fatalf("start %d sent no heartbeat", i+1)
		}
		scs[i] = sc
	}
	r.sessStep()
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &beats[0], &a) || a.Status != SessionRenewed {
		t.Fatalf("start 1's heartbeat answered %+v", a)
	}
	next, later := scs[1], lease.Time{Boot: 2 * sec, Raw: 2 * sec}
	next.Answer(g, 1, &a, later)
	if _, _, age := next.Held(lease.Time{Boot: 3 * sec, Raw: 3 * sec}); age != 0 {
		t.Fatalf("start 1's renewal of request %#x answered start 2's heartbeat %#x", a.Request, beats[1].Request)
	}
	a.Status = SessionFenced
	if next.Answer(g, 1, &a, later); next.Session() == 0 {
		t.Fatalf("start 1's fence of request %#x started start 2's session %d over", a.Request, beats[1].Session)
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
