package meta

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invSessionLease = "no session is fenced while its client's own lease still runs"
	invSessionReads = "a new leader reads the session table back as committed"
	invSessionIDs   = "no session ID is given twice"
	invSessionAcks  = "a version is acknowledged only once every node with a disk up then holds it"
	invOneHolder    = "at most one lock holder"
	invLockOrder    = "a lock reaches its next holder only once its old holder's fence is acknowledged"
	invLocksFree    = "a dead client's locks are free in time"
	invNoTrip       = "the step check never trips for a client that never stood still"
	invOneStart     = "a start sent again makes one session"
)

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
	// issuer is the leader lease it last heard, leaving set while it stops for good, until leftTo at
	// the latest, byeSess the session it left then, and starts the daemons that ran its session before it.
	issuer  Issuer
	byeSess uint64
	leaving bool
	leftTo  core.Tick
	starts  int
}

// sessMsg is a heartbeat of the client's start to control-plane node, or the answer from node's run,
// arriving at at.
type sessMsg struct {
	at     core.Tick
	client int
	node   int
	run    uint64
	reply  bool
	start  int
	beat   SessionBeat
	ans    SessionAnswer
}

// hear notes the leader lease of an answer the client got, as GrantClient.Answer does.
func (c *runClient) hear(a *SessionAnswer) {
	if cmp.Or(cmp.Compare(a.Issuer.Term, c.issuer.Term), cmp.Compare(a.Issuer.Start, c.issuer.Start)) > 0 {
		c.issuer = a.Issuer
	}
}

// No session is fenced while its client's own lease, counted by lease.Holder on clocks at their own
// rates, still runs: through failovers, deposed leaders answering until their leases end, stalls,
// lost and delayed messages, evictions, daemons that die, and each node's and client's time daemon
// slewing CLOCK_BOOTTIME up to 22.6% from its raw clock, a new slew now and then. Every new leader
// reads the table back as committed, no ID is given twice, and a dead daemon's session is fenced
// and acknowledged.
func TestNoSessionIsFencedWhileItsClientsLeaseRuns(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := sessionRun(t, seed, sessionPlants{}, clientPlants{}, "", nil); err != nil {
			t.Fatal(err)
		}
	})
}

// Each planted leader-side bug of the sessions model fences a session whose client's lease runs: an
// eviction fenced at once in the seeded run, and those that few of its seeds show in the fast new leader's
// scenario. A leader lease that starts no count over shows there when the new
// leader steps 10 s before its lease starts, so its count of C started before C's last renewal.
func TestPlantedSessionBugsFenceEarly(t *testing.T) {
	breaksWithin(t, seeds.For(300, 300), "an eviction fenced at once", sessionPlants{evictAtOnce: true}, clientPlants{}, invSessionLease)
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
// seeds of the seeded run: a lock freed when its holder's fence commits reaches its next holder
// before the fence is acknowledged; a version acknowledged by the nodes this leader heard from
// alone is acknowledged while a node with a disk up lacks it; an eviction fenced at once lets two
// clients act on one lock; an acknowledgement that waits for every disk marked down to come back
// keeps a dead client's locks past their bound.
func TestPlantedLockBugsBreakTheLockInvariants(t *testing.T) {
	for _, p := range []struct {
		name string
		n    int
		pl   sessionPlants
		inv  string
	}{
		{"an eviction fenced at once", seeds.For(40, 300), sessionPlants{evictAtOnce: true}, invOneHolder},
		{"a lock freed when its fence commits", seeds.For(163, 300), sessionPlants{releaseOnCommit: true}, invLockOrder},
		{"a fence acknowledged by the nodes heard from", seeds.For(136, 300), sessionPlants{ackReachableOnly: true}, invSessionAcks},
		{"an acknowledgement waiting for down disks", seeds.For(111, 300), sessionPlants{ackWaitsDown: true}, invLocksFree},
	} {
		breaksWithin(t, p.n, p.name, p.pl, clientPlants{}, p.inv)
	}
}

// Each planted client-side bug of the sessions model breaks its invariant in the seeded run: a lease
// kept across Resumed outlasts the leader's count after the client's VM stood
// still; the step check at 1 + lease_drift / 2 trips on a leader more than 0.5% fast,
// and one rate window across a leader node's runs on a run at another rate. A lease counted on CLOCK_BOOTTIME alone outlasts the leader's count once the client's time
// daemon slews it slow. A lease counted from an answer's arrival outlasts it after a delayed answer, which few seeds
// show, so its last answer comes 2 s late in a run of its own. A lease that does not end
// lease_drift early breaks "no session is fenced while its client's own lease still runs" only in
// the drift scenario. In the seeded run the leader's rate bound, taken over one heartbeat,
// overshoots by the run's round trips of tens of milliseconds, more than a rise within the
// headroom; and the plant's margin, less lease_drift, is also its step check's, so a rise there can
// trip it (5 of 200 seeds), which ends the lease, safely, before the leader's count.
func TestPlantedClientSessionBugs(t *testing.T) {
	for _, p := range []struct {
		name string
		n    int
		cp   clientPlants
		inv  string
	}{
		{"leases kept across Resumed", seeds.For(34, 300), clientPlants{ignoreResumed: true}, invSessionLease},
		{"a lease counted on CLOCK_BOOTTIME alone", seeds.For(39, 300), clientPlants{bootOnly: true}, invSessionLease},
		{"the step check at 1 + lease_drift / 2", seeds.For(265, 300), clientPlants{fixedStepCheck: true}, invNoTrip},
		{"one rate window per leader node", seeds.For(36, 300), clientPlants{windowPerNode: true}, invNoTrip},
	} {
		breaksWithin(t, p.n, p.name, sessionPlants{}, p.cp, p.inv)
	}
	if err := driftRun(t, clientPlants{}); err != nil {
		t.Errorf("unplanted drift scenario: %v", err)
	}
	if err := renewRun(t, clientPlants{}, lease.PPM, 2*sec); err != nil {
		t.Errorf("unplanted, its last answer 2 s late: %v", err)
	}
	if err := renewRun(t, clientPlants{countFromReply: true}, lease.PPM, 2*sec); err == nil || !strings.Contains(err.Error(), invSessionLease) {
		t.Errorf("a lease counted from the answer, the last 2 s late: %v", err)
	}
	if err := driftRun(t, clientPlants{noDrift: true}); err == nil || !strings.Contains(err.Error(), invSessionLease) {
		t.Errorf("a lease that does not end lease_drift early, drift scenario: %v", err)
	}
}

// driftRun is renewRun whose leader's clocks rise 0.45% as C dies, within the headroom lease_drift leaves.
func driftRun(t *testing.T, cp clientPlants) error {
	return renewRun(t, cp, lease.PPM+4_500, 0)
}

// renewRun renews client C's session over a network with no delay, its clocks at the leader's
// rate, so that the leader's bound is exact; 15 s in C dies right after a renewal, whose answer arrives late
// after it, and the leader's clocks run at rate from then. The leader steps every 10 ms. The
// run fails if C is fenced while its lease runs, or is not fenced within 25 s.
func renewRun(t *testing.T, cp clientPlants, then uint64, late core.Tick) error {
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
	var last SessionAnswer
	var arrives core.Tick
	for now = step; now < 40*sec; now += step {
		if arrives != 0 && now >= arrives {
			sc.Answer(g, 1, &last, ct())
			arrives = 0
		}
		d := core.Tick(uint64(step) * rate / lease.PPM)
		r.now, r.raw = r.now+d, r.raw+d
		r.sessStep()
		var b SessionBeat
		if !dead && sc.Beat(g, ct(), &b) {
			var a SessionAnswer
			ok := r.ctl.Renew(r.at(), true, &b, &a)
			if now >= 15*sec {
				rate, dead = then, true
			}
			switch {
			case ok && dead && late > 0:
				last, arrives = a, now+late
			case ok:
				sc.Answer(g, 1, &a, ct())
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
// first seeds of the seeded run.
func TestASessionTxnWithoutItsHeadCheckGivesAnIDTwice(t *testing.T) {
	breaksWithin(t, seeds.For(285, 300), "no head check", sessionPlants{noHeadCheck: true}, clientPlants{}, invSessionIDs)
}

// scan fails t unless a run with bug planted fails with an error that holds want at one of n seeds from first.
func scan(t *testing.T, first uint64, n int, bug, want string, run func(seed uint64) error) {
	t.Helper()
	if !seeds.Catch(t, nil, first, n, func(seed uint64) (bool, error) {
		err := run(seed)
		return err != nil && strings.Contains(err.Error(), want), err
	}) {
		t.Errorf("%s: no run failed with %q", bug, want)
	}
}

// breaksWithin fails t unless the seeded run with pl, checking inv alone, breaks inv in one of the first n seeds.
func breaksWithin(t *testing.T, n int, bug string, pl sessionPlants, cp clientPlants, inv string) {
	t.Helper()
	scan(t, 0, n, bug, inv, func(seed uint64) error { return sessionRun(t, seed, pl, cp, inv, nil) })
}

func sessionRun(t *testing.T, seed uint64, pl sessionPlants, cp clientPlants, only string, fz *sessFuzzer) error {
	return sessionRunCalls(t, seed, pl, cp, only, fz, &sim.Calls{}, nil, 0)
}

// sessionRunCalls is sessionRun with calls as its registry of each client's start, at twice the
// client's number, and heartbeat, one above: a client sends each again until it is answered, so one
// open for the run's last sessQuiet, with no fault in its last 50 s, has hung. Its leaders take
// every ask to evict, as the sessions model does: a fence must be safe whenever its eviction comes.
// With by, some daemons stop for good. With slow, each commit takes up to that long while there are faults,
// and failovers and asks to evict are rarer, so that sessions live until their leases run out on a leader.
func sessionRunCalls(t *testing.T, seed uint64, pl sessionPlants, cp clientPlants, only string, fz *sessFuzzer, calls *sim.Calls, by *byeRuns, slow core.Tick) error {
	const step, faultsEnd, end, sessQuiet = core.Tick(10_000), 90 * sec, 140 * sec, 10 * sec
	pl.evictBarred = true
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 7))
	lag := rand.New(rand.NewPCG(sim.Salted(seed), 8))
	part := rand.New(rand.NewPCG(sim.Salted(seed), 9))
	lk := rand.New(rand.NewPCG(sim.Salted(seed), 10))
	fly := rand.New(rand.NewPCG(sim.Salted(seed), 11))
	cf := rand.New(rand.NewPCG(sim.Salted(seed), 12))
	sw := rand.New(rand.NewPCG(sim.Salted(seed), 13))
	sl := rand.New(rand.NewPCG(sim.Salted(seed), 14))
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
	var leaseFrom, stallTo, firstStep core.Tick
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
	if by != nil {
		by.clients = clients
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
			fz.took(s, fences)
			if id, ok := startedAs[k]; ok && id != s.ID && fences[id] == 0 && twice == nil {
				twice = fmt.Errorf("start %+v made session %d while %d is live", k, s.ID, id)
			}
			startedAs[k] = s.ID
			if int(s.Node) >= len(clients) || cf.IntN(4) == 0 {
				continue
			}
			if c := clients[s.Node]; c.sc.Started(s.Request, s.ID) {
				c.startedAt = now
				calls.Answer(2 * uint64(s.Node))
			}
		}
	}
	// A disk counts as it was at the commit: one down then may be up, its node still behind, by the end of the run's step.
	var held [5]chunkstore.SessionTable
	var ackedSeen uint64
	var early error
	propose := func(in *ControlInputs) bool {
		in.Now, firstStep = r.now, min(firstStep, now)
		proposed := r.propose(fz.pool(r, in))
		take(r.started)
		return proposed
	}
	var landsAt core.Tick
	land := func() {
		landsAt = 0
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
		if acked := r.ctl.SessionTable().Acked; acked > ackedSeen {
			ackedSeen = acked
			for _, d := range r.ctl.Disks() {
				if d.Up && held[d.Node].Version < acked && early == nil {
					early = fmt.Errorf("version %d acknowledged while node %d holds %d", acked, d.Node, held[d.Node].Version)
				}
			}
		}
	}
	commit := func(in *ControlInputs) {
		if landsAt != 0 {
			land()
		}
		if propose(in) {
			land()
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
	fz.register(&inv, seed)
	inv.Register(invSessionAcks, func() error { return early })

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
	var owed fenceClock
	var late error
	inv.Register(invLocksFree, func() error { return late })

	// The lock's owner, a shard holding the inode's lock keys, frees a key whose session is not
	// Holding in the committed table, and grants nothing to a session fenced there.
	own, lockInode := newFS(t), RootInode
	lockOp := func(c *runClient, mode byte) {
		if mode == 0 {
			if r := own.do(own.f.Unlock(lockInode, c.mode, c.sc.Session(), nil, nil, 0)); r.FailedCheck > 0 {
				t.Fatalf("an unlock failed check %d, where only its key's may, once another Lock freed it for a session not Holding", r.FailedCheck)
			}
			c.mode = 0
			return
		}
		var keys []Holder
		for _, kv := range (&fsWork{h: own}).scan(lockInode, InodeLock) {
			var k Key
			if err := DecodeKey(kv.Key, &k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, Holder{k.Mode, k.Session, r.ctl.Holding(k.Session), nil})
		}
		err := own.f.Lock(lockInode, mode, c.sc.Session(), keys, nil, 0, 0)
		if errors.Is(err, ErrLocked) {
			return
		}
		own.ok(err)
		for _, k := range keys {
			if k.Live || k.Session == c.sc.Session() || mode == LockShared && k.Mode != LockExclusive {
				continue
			}
			if r.ctl.SessionTable().Acked < fences[k.Session] && misordered == nil {
				misordered = fmt.Errorf("session %d's lock went to session %d before its fence %d was acknowledged, table %+v, at %v", k.Session, c.sc.Session(), fences[k.Session], r.ctl.SessionTable(), now)
			}
		}
		c.mode, c.lockSess = mode, c.sc.Session()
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
			if slow != 0 {
				nextFail += 30 * sec
			}
			if landsAt != 0 {
				land()
			}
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
			r.ctl.plant, firstStep = pl, end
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
			owed.stalled()
		}
		if faults && deaths < 2 && rng.IntN(4000) == 0 {
			if c := clients[rng.IntN(len(clients))]; !c.dead && othersLive(clients, c) {
				c.dead, c.diedAt = true, now
				i := uint64(slices.Index(clients, c))
				calls.Forget(2 * i)
				calls.Forget(2*i + 1)
			}
			deaths++
		}
		if cut >= 0 && now >= cutTo {
			cut = -1
		}
		if faults && cut < 0 && part.IntN(2000) == 0 {
			cut, cutAt, cutTo = part.IntN(5), now, now+2*sec+core.Tick(part.IntN(26))*sec
		}
		if faults && rng.IntN(300) == 0 && (slow == 0 || sl.IntN(20) == 0) {
			_ = r.ctl.Evict(clients[rng.IntN(len(clients))].sc.Session(), 0, r.now)
		}
		// A client's VM stands still with every clock frozen, and resumes; a control-plane node's
		// rate rises within the headroom a margin leaves, once a run.
		if faults && cf.IntN(6000) == 0 {
			if c := clients[cf.IntN(len(clients))]; !c.dead && now > c.stopTo {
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
		// Now and then a node's or a client's time daemon, each on its own, sets a new slew.
		if sw.IntN(500) == 0 {
			var clk *sessClock
			if k := sw.IntN(len(nodes) + len(clients)); k < len(nodes) {
				clk = &nodes[k]
			} else if c := clients[k-len(nodes)]; !stopped(c) {
				clk = &c.clk
			}
			clk.reslew(now, sw)
		}
		stalled := now < stallTo
		fz.step(r, faults && !stalled, setNow, now >= leaseFrom, now)

		due, msgs = append(due[:0], msgs...), msgs[:0]
		for _, m := range due {
			if m.at > now || !m.reply && m.node == r.l && stalled {
				msgs = append(msgs, m)
				continue
			}
			c := clients[m.client]
			if m.reply && m.start != c.starts {
				continue
			}
			if m.reply {
				c.hear(&m.ans)
				if !c.dead && !stopped(c) {
					calls.Answer(2*uint64(m.client) + 1)
				}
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
				msgs = append(msgs, sessMsg{at: now + d, client: m.client, node: m.node, run: runs[m.node], reply: true, start: m.start, ans: a})
			}
		}

		for i, c := range clients {
			if c.dead || stopped(c) {
				continue
			}
			if msgs = by.step(msgs, c, i, r.l, now, faults); c.dead || c.leaving {
				continue
			}
			if req, ok := c.sc.Starting(); ok {
				if !stalled && now >= c.startAt {
					r.ctl.StartSession(uint32(i), req)
					calls.Open(2*uint64(i), "start", now)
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
			calls.Open(2*uint64(i)+1, "heartbeat", now)
			if rng.IntN(20) != 0 {
				msgs = append(msgs, sessMsg{at: now + ticks(3), client: i, node: c.to, start: c.starts, beat: b})
			}
		}
		for _, c := range clients {
			if c.dead || c.leaving || stopped(c) || c.sc.Session() == 0 || lk.IntN(150) != 0 {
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
					r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Blocks: 1 << 28}}, Sessions: held[n].Version})
					r.beat(n, 0, false)
				}
				r.event(0, nil)
			}
			in := &ControlInputs{Raw: r.raw, Leased: now >= leaseFrom}
			switch {
			case slow == 0 || !faults:
				commit(in)
			case landsAt == 0 && propose(in):
				landsAt = now + core.Tick(sl.Int64N(int64(slow)))
			case landsAt != 0 && now >= landsAt:
				land()
			}
		}

		// A fenced session leaves the table within a heartbeat interval of the moment every node with a
		// disk up holds its fence, counted from a stall's end, as the run drops the rounds a stall spans,
		// and not counting time in which the leader lacks its lease, a node it hears from lags the table
		// (the model's Urgent takes no time for that), or a cut-off node's disk is not yet due its down
		// mark: node_down_after on the leader's boot clock from the later of the cut's start and a
		// stall's end, or MoveAfter, a heartbeat and node_down_after from the lease start or the later
		// first step, where the detector starts, plus 3 s: two of the run's once-a-second detector
		// events (a new leader's first, then the check that marks the disk down) on a boot clock up to 35% fast.
		// A dead client's session is fenced within dead_wait on the leader's clocks from its death, its
		// start, the leader's lease start or a stall's end, whichever is last, plus a run step (100 ms):
		// the leader counts a start from its next step, where a real host steps after each answer.
		tbl := r.ctl.SessionTable()
		disks := r.ctl.Disks()
		countable := now >= leaseFrom && !stalled
		boot := nodes[r.l].at(now).Boot
		silent := boot-nodes[r.l].at(max(cutAt, stallTo)).Boot < chunkstore.NodeDownAfter+3*sec ||
			boot-nodes[r.l].at(max(leaseFrom, firstStep)).Boot < MoveAfter+chunkstore.RetryAfter+chunkstore.NodeDownAfter+3*sec
		for _, d := range disks {
			if int(d.Node) == cut {
				countable = countable && !(d.Up && silent)
			} else {
				countable = countable && !(d.Up && held[d.Node].Version < tbl.Version)
			}
		}
		for _, e := range tbl.Sessions {
			if e.Fenced != 0 && countable {
				if owed.late(e.ID, step) && late == nil {
					late = fmt.Errorf("session %d fenced in version %d is still in the table %+v at %v", e.ID, e.Fenced, tbl, now)
				}
			}
		}
		for i, c := range clients {
			if !c.dead || c.sc.Session() == 0 || r.fenced(c.sc.Session()) || now < leaseFrom || stalled {
				continue
			}
			a, b := nodes[r.l].at(max(c.diedAt, c.startedAt, leaseFrom, stallTo)), nodes[r.l].at(now)
			if min(b.Boot-a.Boot, b.Raw-a.Raw) > DeadWait+sec/4+sec/10 && late == nil {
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
	if err := calls.Unanswered(end - sessQuiet); err != nil {
		return fmt.Errorf("seed %d: %w", seed, err)
	}
	return nil
}

func TestADroppedAnswerFailsTheSessionRun(t *testing.T) {
	scan(t, 0, seeds.For(196, 300), "an answer dropped", "unanswered", func(seed uint64) error {
		return sessionRunCalls(t, seed, sessionPlants{}, clientPlants{}, "", nil, &sim.Calls{Drop: 1}, nil, 0)
	})
}
