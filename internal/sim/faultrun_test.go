package sim_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// resumedRule checks a trace against core.Resumed's rule: after a pause that moved the marker or a
// suspend whose BOOTTIME gain reached the threshold, each loop's next pass starts with one Resumed,
// and there is no other Resumed.
func resumedRule(tr []byte) error {
	type loopKey struct {
		node uint32
		loop uint16
	}
	owed := map[loopKey]bool{}
	pausedAt := map[loopKey]trace.Record{}
	for line := range bytes.Lines(tr) {
		r, err := trace.Parse(bytes.TrimSuffix(line, []byte{'\n'}))
		if err != nil {
			return err
		}
		k := loopKey{r.Node, r.Loop}
		switch r.Name {
		case trace.EvDrop:
		case trace.EvCrash, trace.EvRestart:
			owed[k] = false
		case trace.EvPause:
			pausedAt[k] = r
		case trace.EvResume:
			p := pausedAt[k]
			switch clock.Stop(p.Fields[0]) {
			case clock.Restore, clock.HeldMigration:
				owed[k] = true
			case clock.Suspend:
				owed[k] = owed[k] || r.Tick-p.Tick >= core.ResumeThreshold
			}
		case trace.EvResumed:
			if !owed[k] {
				return fmt.Errorf("a Resumed no pause called for: %s", line)
			}
			owed[k] = false
		default:
			if owed[k] {
				return fmt.Errorf("a pass after a pause began without Resumed: %s", line)
			}
		}
	}
	return nil
}

// pinger pings a random peer with up to 4 requests outstanding, 30 times per incarnation.
type pinger struct {
	m     *echo
	peers []core.NodeID
	r     *core.Rand
	left  int
}

func (p *pinger) Ready() bool { return p.left > 0 && p.m.reqs.InFlight() < 4 }

func (p *pinger) Next(ctx *core.Context, out []core.Action) []core.Action {
	p.left--
	return p.m.ping(ctx, p.peers[p.r.Below(uint64(len(p.peers)))], out)
}

func faultSettings() sim.Settings {
	set := sim.DefaultSettings()
	set.NetJitter = 200
	set.FailAfter = 3 * second
	set.DropNum, set.DropDen = 1, 50
	set.DupNum, set.DupDen = 1, 50
	set.CrashNum, set.CrashDen = 1, 500
	set.RebootNum, set.RebootDen = 1, 500
	set.PauseNum, set.PauseDen = 1, 300
	set.PartitionNum, set.PartitionDen = 1, 200
	set.ClockNum, set.ClockDen = 1, 50
	return set
}

// faultRun runs three pinging nodes under every network and clock fault, checking the driver
// contract after every step, then heals the network and settles it with no more faults.
func faultRun(t *testing.T, seed uint64) *cluster { return faultRunOf(t, seed, false) }

// faultRunOf is faultRun with echoes that ignore timeouts and lost peers if neverGivesUp; each node's echo keeps its
// requests in the run's calls, keyed by the node and its incarnation.
func faultRunOf(t *testing.T, seed uint64, neverGivesUp bool) *cluster {
	const n = 3
	c := &cluster{s: sim.New(seed, faultSettings()), m: make([]*echo, n), id: make([]core.NodeID, n)}
	for i := range n {
		c.s.AddNode(sim.DefaultClock, nil, func(nd *sim.Node) {
			key := uint64(i) << 48
			if old := c.m[i]; old != nil {
				for id := core.RequestID(1); id < old.next; id++ {
					c.calls.Forget(old.key | uint64(id))
				}
				key = old.key + 1<<32
			}
			c.m[i] = newEcho()
			c.m[i].calls, c.m[i].key, c.m[i].neverGivesUp = &c.calls, key, neverGivesUp
			c.id[i] = nd.Start(c.m[i], nil)
			var peers []core.NodeID
			for j := range uint32(n) {
				if j != uint32(i) {
					peers = append(peers, core.NodeID{Node: j})
				}
			}
			nd.AddActor(c.id[i], &pinger{m: c.m[i], peers: peers, r: nd.Fork(), left: 30})
		})
	}
	var inv sim.Invariants
	inv.Register("driver contract", c.s.DriverContract)
	inv.Register("clock rates", func() error {
		for i := range uint32(n) {
			m := c.s.Node(i).Clock()
			if r := m.Rate(); r < clock.Unit-clock.Unit*9/200 || r > clock.Unit+clock.Unit*9/200 {
				return fmt.Errorf("node %d raw rate %d", i, r)
			}
			if sl := m.Slew(); sl > 226_000_000 || sl < -226_000_000 {
				return fmt.Errorf("node %d slew %d", i, sl)
			}
		}
		return nil
	})
	for range 3000 {
		if !c.s.Step() {
			break
		}
		if err := inv.Check(); err != nil {
			t.Fatalf("seed %d step %d: %v", seed, c.s.Steps(), err)
		}
	}
	for a := range uint32(n) {
		for b := range uint32(n) {
			c.s.Heal(a, b)
		}
	}
	for range 100_000 {
		cs := c.s.Choices()
		if len(cs) == 0 {
			break
		}
		c.s.Take(cs[0])
		if err := inv.Check(); err != nil {
			t.Fatalf("seed %d step %d: %v", seed, c.s.Steps(), err)
		}
	}
	return c
}

func TestFaultsKeepTheDriverContractAndTheResumedRule(t *testing.T) {
	seen := map[string]int{}
	seeds.Run(t, 0, 20, func(seed uint64) {
		c := faultRun(t, seed)
		if err := c.calls.Unanswered(c.s.Time()); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for _, name := range []string{"Resumed", "PeerLost", "Drop", "Pause stop=1", "Pause stop=3", "Pause stop=4", "Pause stop=5", "lost=1", "Restart", "NetRecv"} {
			seen[name] += bytes.Count(c.s.Trace(), []byte(" "+name))
		}
		for i, m := range c.m {
			if !c.s.Node(uint32(i)).Up() || c.live(i) != 0 || m.reqs.InFlight() != 0 {
				t.Fatalf("seed %d node %d: up %v, %d buffers live, %d requests tracked once settled", seed, i, c.s.Node(uint32(i)).Up(), c.live(i), m.reqs.InFlight())
			}
		}
		tr := c.s.Trace()
		if err := resumedRule(tr); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := trace.Check(tr); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if err := sim.CompareTraces(tr, faultRun(t, seed).s.Trace()); err != nil {
			t.Fatalf("seed %d replays differently: %v", seed, err)
		}
	})
	if !seeds.Default() {
		return
	}
	for name, n := range seen {
		if n == 0 {
			t.Errorf("no %q in 20 seeds' traces", name)
		}
	}
	t.Logf("%v", seen)
}

// An echo that ignores its timeouts and lost peers keeps the requests whose replies the faults lost
// open, which the fault run's calls report once it settles.
func TestADroppedAnswerFailsTheFaultRun(t *testing.T) {
	c := faultRunOf(t, 0, true)
	if err := c.calls.Unanswered(c.s.Time()); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("echoes that never give up: %v", err)
	}
}
