package meta

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invFuzzRenews = "a fenced or evicted session's start or beat renews nothing and is granted no space"

// sessFuzzer is the protocol fuzzer on the session run's leader: while faults run, now and then
// it picks a session the committed table holds fenced, or one the leader is evicting, and sends
// the leader that session's heartbeat or, for a fenced one, its daemon's start again, as a
// daemon that missed its fence would, each heartbeat asking for space in the run's pool. No answer
// may renew the session or grant it space, and no start may be answered with it. It counts what it
// sent of each kind over every run it joins, and in fencedRoom and evictedRoom the heartbeats sent
// while the leader had space to grant; nil sends nothing.
type sessFuzzer struct {
	rng                     *rand.Rand
	fenced, evicted, starts int
	fencedRoom, evictedRoom int
	err                     error
}

// pool returns in with the run's five disks, after it staged pool 1 on them, 1 replica, if the
// table lacks it, and reported its PGs recovered if not, so the leader has space to grant.
func (f *sessFuzzer) pool(r *ctlRun, in *ControlInputs) *ControlInputs {
	if f == nil {
		return in
	}
	in.Disks = disks(0, 1, 2, 3, 4)
	if len(r.ctl.Table().Pools) > 0 {
		r.heal(true)
	} else if err := r.ctl.SetPool(1, chunkstore.PoolSpec{Replicas: new(1), MinLive: new(1), PGCount: new(uint32(8))}, in.Disks); err != nil {
		r.t.Fatal(err)
	}
	return in
}

// register registers the fuzzer's invariant for a run at seed, which draws its messages.
func (f *sessFuzzer) register(inv *sim.Invariants, seed uint64) {
	if f != nil {
		f.rng, f.err = rand.New(rand.NewPCG(sim.Salted(seed), 14)), nil
		inv.Register(invFuzzRenews, func() error { return f.err })
	}
}

// took checks a start the leader answered: never with a session the table holds fenced.
func (f *sessFuzzer) took(s SessionStart, fences map[uint64]uint64) {
	if f != nil && fences[s.ID] != 0 && f.err == nil {
		f.err = fmt.Errorf("%s: start %+v answered with session %d, fenced in version %d", invFuzzRenews, s, s.ID, fences[s.ID])
	}
}

// step sends, on one step in ten while on, the fuzzer's next message to r's leader at the clocks
// at returns, holding its lease if leased.
func (f *sessFuzzer) step(r *ctlRun, on bool, at func() lease.Time, leased bool, now core.Tick) {
	if f == nil || !on || f.rng.IntN(10) != 0 {
		return
	}
	var pick []SessionEntry
	for _, e := range r.ctl.SessionTable().Sessions {
		if e.Fenced != 0 || r.ctl.evicting(e.ID) {
			pick = append(pick, e)
		}
	}
	if len(pick) == 0 {
		return
	}
	e := pick[f.rng.IntN(len(pick))]
	if e.Fenced != 0 && f.rng.IntN(3) == 0 {
		if r.ctl.StartSession(e.Node, e.Start) {
			f.starts++
		}
		return
	}
	b := SessionBeat{Session: e.ID, Incarnation: e.Incarnation, Pools: []PoolBeat{{Pool: 1, Ask: mib(10)}}}
	if e.Fenced != 0 {
		b.Incarnation += f.rng.Uint64N(3)
	}
	var a SessionAnswer
	if !r.ctl.Renew(at(), leased, &b, &a) {
		return
	}
	room := 0
	if pg := r.ctl.poolGrant(1); pg != nil && !pg.held && r.ctl.limit(pg) > pg.total {
		room = 1
	}
	if e.Fenced != 0 {
		f.fenced, f.fencedRoom = f.fenced+1, f.fencedRoom+room
	} else {
		f.evicted, f.evictedRoom = f.evicted+1, f.evictedRoom+room
	}
	if (a.Status == SessionRenewed || a.Grants[0].Grant != 0) && f.err == nil {
		f.err = fmt.Errorf("%s: session %+v's heartbeat answered %+v at %v", invFuzzRenews, e, a, now)
	}
}

// evicting reports whether the leader is evicting session id.
func (c *Control) evicting(id uint64) bool {
	for i := range c.timers {
		if c.timers[i].id == id {
			return c.timers[i].evict
		}
	}
	return false
}

// The session run with the protocol fuzzer on its leader: a fenced or evicted session's heartbeat
// renews nothing and is granted no space, and a fenced session's start sent again is not answered
// with that session. Over its own seeds the fuzzer sends each kind, the heartbeats also while the
// leader has space to grant.
func TestTheProtocolFuzzerRenewsNoFencedOrEvictedSession(t *testing.T) {
	var f sessFuzzer
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := sessionRun(t, seed, sessionPlants{}, clientPlants{}, "", &f); err != nil {
			t.Fatal(err)
		}
	})
	sent := fmt.Sprintf("the fuzzer sent %d heartbeats of fenced sessions, %d with space to grant, %d of evicted ones, %d with space to grant, and %d starts", f.fenced, f.fencedRoom, f.evicted, f.evictedRoom, f.starts)
	if seeds.Default() && (f.fencedRoom == 0 || f.evictedRoom == 0 || f.starts == 0) {
		t.Fatal(sent)
	}
	t.Log(sent)
}

// With each of the leader's checks removed, the fuzzer's heartbeat or start renews a fenced or
// evicted session, or is granted space; each scan's rate was measured over 60 seeds.
func TestPlantedSessionChecksFailTheFuzzer(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name string
		pl   sessionPlants
		n    int
	}{
		{"a fenced session still in the table renewed", sessionPlants{fencedRenews: true}, seeds.For(52, 60)},
		{"a session being evicted renewed", sessionPlants{evictedRenews: true}, seeds.For(60, 60)},
		{"a fenced session's start answered with it", sessionPlants{fencedStarts: true}, seeds.For(52, 60)},
		{"a fenced session still in the table granted space", sessionPlants{fencedGrants: true}, seeds.For(52, 60)},
		{"a session being evicted granted space", sessionPlants{evictedGrants: true}, seeds.For(60, 60)},
	} {
		if !seeds.Catch(t, &budget, 0, p.n, func(seed uint64) (bool, error) {
			err := sessionRun(t, seed, p.pl, clientPlants{}, invFuzzRenews, &sessFuzzer{})
			return err != nil && strings.Contains(err.Error(), invFuzzRenews), err
		}) {
			t.Errorf("%s: the scan broke no %q", p.name, invFuzzRenews)
		}
	}
}
