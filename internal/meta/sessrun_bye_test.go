package meta

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// byeRuns has daemons of the session run stop for good at drawn times: each says goodbye until it left
// or is killed, half the time after its first and else within a second, and is then gone, or, one time in two, followed by a successor that resumes
// its session. A goodbye is lost, sent twice or up to 8 s late.
type byeRuns struct {
	rng                             *rand.Rand
	plant                           clientPlants
	calls                           *sim.Calls
	clients                         []*runClient
	leaves, left, successors, lates int
}

func (y *byeRuns) step(msgs []sessMsg, c *runClient, i, leader int, now core.Tick, faults bool) []sessMsg {
	if y == nil {
		return msgs
	}
	t := c.clk.at(now)
	if faults && !c.leaving && c.sc.Session() != 0 && y.rng.IntN(1500) == 0 {
		c.byeSess = c.sc.Session()
		c.sc.Leave(t.Boot)
		c.leaving, c.leftTo = true, now+sec/100
		if y.rng.IntN(2) == 0 {
			c.leftTo = now + core.Tick(y.rng.IntN(101))*sec/100
		}
		y.leaves++
		y.calls.Forget(2 * uint64(i))
		y.calls.Forget(2*uint64(i) + 1)
	}
	if !c.leaving {
		return msgs
	}
	if c.sc.Left() || now >= c.leftTo {
		if c.sc.Left() {
			y.left++
		}
		c.starts++
		c.leaving, c.issuer = false, Issuer{}
		if c.dead, c.diedAt = y.rng.IntN(2) == 0 && othersLive(y.clients, c), now; c.dead {
			return msgs
		}
		y.successors++
		c.sc = NewSessionClient(clientLease, uint32(i), uint64(y.rng.Uint32())<<32, core.NewRand(y.rng.Uint64()))
		c.sc.plant = y.plant
		c.sc.Resume(c.byeSess, uint64(c.starts)+1)
		return msgs
	}
	if now >= c.learn {
		c.to = leader
	}
	var b SessionBeat
	if !c.sc.Goodbye(t, c.issuer, &b) {
		return msgs
	}
	for range y.rng.IntN(3) {
		d := core.Tick(y.rng.IntN(4)) * sec / 100
		if y.rng.IntN(4) == 0 {
			d = core.Tick(y.rng.IntN(800)) * sec / 100
			y.lates++
		}
		msgs = append(msgs, sessMsg{at: now + d, client: i, node: c.to, start: c.starts, beat: b})
	}
	return msgs
}

// othersLive reports whether a client beside c runs: a run whose last one is gone checks nothing more.
func othersLive(clients []*runClient, c *runClient) bool {
	return slices.ContainsFunc(clients, func(o *runClient) bool { return o != c && !o.dead })
}

func byeSessionRun(t *testing.T, seed uint64, pl sessionPlants, cp clientPlants, only string) (*byeRuns, error) {
	calls := &sim.Calls{}
	y := &byeRuns{rng: rand.New(rand.NewPCG(sim.Salted(seed), 14)), plant: cp, calls: calls}
	return y, sessionRunCalls(t, seed, pl, cp, only, nil, calls, y)
}

// Daemons that stop for good among the session run's faults, successors that resume some of their
// sessions, and goodbyes lost, repeated and late break none of the run's invariants: no session is
// fenced while the lease of a daemon that runs it lasts.
func TestSessionsHoldWhileDaemonsLeave(t *testing.T) {
	var sum byeRuns
	seeds.Run(t, 0, 20, func(seed uint64) {
		y, err := byeSessionRun(t, seed, sessionPlants{}, clientPlants{}, "")
		if err != nil {
			t.Fatal(err)
		}
		sum.leaves, sum.left, sum.successors, sum.lates = sum.leaves+y.leaves, sum.left+y.left, sum.successors+y.successors, sum.lates+y.lates
	})
	t.Logf("%d daemons left, %d heard their fence, %d successors, %d late goodbyes", sum.leaves, sum.left, sum.successors, sum.lates)
}

// A daemon that keeps its lease past its goodbye, and a leader that takes a dead daemon's late one,
// fence a session under a lease in the run too.
func TestPlantedGoodbyeBugsFenceEarly(t *testing.T) {
	for _, p := range []struct {
		name string
		pl   sessionPlants
		cp   clientPlants
	}{
		{"a goodbye under the lease", sessionPlants{}, clientPlants{byeLeased: true}},
		{"an older incarnation's goodbye", sessionPlants{byeAnyInc: true}, clientPlants{}},
	} {
		failed := uint64(0)
		for seed := range uint64(40) {
			if _, err := byeSessionRun(t, seed, p.pl, p.cp, invSessionLease); err != nil && strings.Contains(err.Error(), invSessionLease) {
				failed++
			}
		}
		t.Logf("%s: %d of 40 seeds", p.name, failed)
		if failed == 0 {
			t.Errorf("%s: 40 seeds fenced no session early", p.name)
		}
	}
}
