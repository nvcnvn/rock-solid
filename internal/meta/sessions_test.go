package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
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
