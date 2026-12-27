package meta

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// replacedWithin is how long the leader may take to replace a halted voter once refill_after has
// run and the faults are over: every node down then is heard from and its disk marked up again.
const replacedWithin = chunkstore.NodeDownAfter + 10*sec

// lostLogRun halts one voter of group 2 on a lost log while the leader fails over, heartbeats are
// lost and nodes fall silent for up to 20 s, and checks that the voter stays for refill_after and
// is on another node replacedWithin after that and after the faults. With unreported, its node
// leaves the halt out of its reports.
func lostLogRun(t *testing.T, seed uint64, unreported bool) error {
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 11))
	r, in := poolRun(t)
	within := func(d core.Tick) core.Tick { return core.Tick(rng.Int64N(int64(d/sec)+1)) * sec }
	g := &r.ctl.ShardMap().Groups[1]
	v := g.Voters[rng.IntN(len(g.Voters))]
	haltAt := r.now + within(60*sec)
	due := haltAt + chunkstore.RefillAfter
	faultsEnd := haltAt + within(chunkstore.RefillAfter+60*sec)
	var silent [5]core.Tick
	for end := max(due, faultsEnd) + replacedWithin; r.now < end; {
		r.now, r.raw = r.now+sec, r.raw+sec
		faults := r.now < faultsEnd
		if faults && rng.IntN(30) == 0 {
			r.failover()
		}
		if faults && rng.IntN(60) == 0 {
			silent[rng.IntN(len(silent))] = min(r.now+within(20*sec), faultsEnd)
		}
		for n := range uint32(len(silent)) {
			if r.now < silent[n] || faults && rng.IntN(10) == 0 {
				continue
			}
			nr := NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n)}}}
			for _, g := range r.ctl.ShardMap().Groups {
				for _, w := range g.Voters {
					if w.Node == n {
						nr.Replicas = append(nr.Replicas, ReplicaReport{Group: g.ID, ID: w.ID, ConfIndex: 1, Voters: planIDs(&g)})
					}
				}
			}
			if n == v.Node && r.now >= haltAt && !unreported {
				nr.Halts = []HaltReport{{Group: 2, ID: v.ID, Index: 2, Cause: HaltLostLog, Age: r.now - haltAt}}
			}
			r.heartbeat(&nr)
			r.beat(n, 0, false)
		}
		r.event(0, nil)
		for r.settle(in) {
		}
		if g := &r.ctl.ShardMap().Groups[1]; !slices.Contains(g.Voters, v) {
			switch {
			case r.now < due:
				return fmt.Errorf("seed %d: voter %+v, halted at %v, was replaced at %v, short of refill_after: %+v", seed, v, haltAt, r.now, g.Voters)
			case len(g.Voters) != Voters || slices.Contains(voterNodes(g), v.Node):
				return fmt.Errorf("seed %d: voter %+v, halted on a lost log, was replaced by %+v", seed, v, g.Voters)
			}
			return nil
		}
	}
	return fmt.Errorf("seed %d: voter %+v, halted on a lost log at %v, is not replaced by %v, faults over at %v: %+v", seed, v, haltAt, r.now, faultsEnd, r.ctl.ShardMap().Groups[1].Voters)
}

// A voter halted on a lost log is replaced on another node within a bound of refill_after, however
// the leader fails over and heartbeats are lost meanwhile, and not sooner.
func TestAVoterHaltedOnALostLogIsReplacedAcrossFailovers(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := lostLogRun(t, seed, false); err != nil {
			t.Fatal(err)
		}
	})
}

// A voter whose halt never reaches the leader stays, and fails the run.
func TestAHaltedVoterLeftInPlaceFailsTheLostLogRun(t *testing.T) {
	if err := lostLogRun(t, 0, true); err == nil || !strings.Contains(err.Error(), "is not replaced by") {
		t.Fatalf("a halted voter left in place passes the run: %v", err)
	}
}
