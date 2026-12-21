package meta

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invFuzzRenews = "a fenced or evicted session's start or beat renews nothing"

// sessFuzzer is the protocol fuzzer on the session run's leader: while faults run, now and then
// it picks a session the committed table holds fenced, or one the leader is evicting, and sends
// the leader that session's heartbeat or, for a fenced one, its daemon's start again, as a
// daemon that missed its fence would. No answer may renew the session, and no start may be
// answered with it. It counts what it sent of each kind over every run it joins; nil sends nothing.
type sessFuzzer struct {
	rng                     *rand.Rand
	fenced, evicted, starts int
	err                     error
}

// register registers the fuzzer's invariant for a run at seed, which draws its messages.
func (f *sessFuzzer) register(inv *sim.Invariants, seed uint64) {
	if f != nil {
		f.rng, f.err = rand.New(rand.NewPCG(seed, 14)), nil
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
	b := SessionBeat{Session: e.ID, Incarnation: e.Incarnation}
	if e.Fenced != 0 {
		b.Incarnation += f.rng.Uint64N(3)
	}
	var a SessionAnswer
	if !r.ctl.Renew(at(), leased, &b, &a) {
		return
	}
	if e.Fenced != 0 {
		f.fenced++
	} else {
		f.evicted++
	}
	if a.Status == SessionRenewed && f.err == nil {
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
// renews nothing, and a fenced session's start sent again is not answered with that session. Over
// its own seeds the fuzzer sends each kind.
func TestTheProtocolFuzzerRenewsNoFencedOrEvictedSession(t *testing.T) {
	var f sessFuzzer
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := sessionRun(t, seed, sessionPlants{}, clientPlants{}, "", &f); err != nil {
			t.Fatal(err)
		}
	})
	if seeds.Default() && (f.fenced == 0 || f.evicted == 0 || f.starts == 0) {
		t.Fatalf("the fuzzer sent %d heartbeats of fenced sessions, %d of evicted ones and %d starts", f.fenced, f.evicted, f.starts)
	}
	t.Logf("the fuzzer sent %d heartbeats of fenced sessions, %d of evicted ones and %d starts", f.fenced, f.evicted, f.starts)
}

// With each of the leader's checks removed, the fuzzer's heartbeat or start renews a fenced or
// evicted session; each scan's rate was measured over 60 seeds.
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
	} {
		if !seeds.Catch(t, &budget, 0, p.n, func(seed uint64) (bool, error) {
			err := sessionRun(t, seed, p.pl, clientPlants{}, invFuzzRenews, &sessFuzzer{})
			return err != nil && strings.Contains(err.Error(), invFuzzRenews), err
		}) {
			t.Errorf("%s: the scan broke no %q", p.name, invFuzzRenews)
		}
	}
}
