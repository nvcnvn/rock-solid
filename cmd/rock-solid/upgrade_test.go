package main

import (
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// upgradeCluster is a cluster a walk reads and restarts: a restarted node answers no read for a
// seeded few, under a new run after, and status reads Degraded for a seeded few more.
type upgradeCluster struct {
	t                  *testing.T
	rng                *rand.Rand
	runs               map[uint32]uint64
	down, degraded     int
	state              upgradeState
	restarted, exports []uint32
	// healthyAfter is whether a read showed Healthy with the last restarted node back since its restart.
	healthyAfter bool
	reads        int
	pauseAt      int
	at           time.Time
}

func newUpgradeCluster(t *testing.T, seed uint64) *upgradeCluster {
	return &upgradeCluster{t: t, rng: rand.New(rand.NewPCG(seed, seed)), runs: map[uint32]uint64{1: 10, 2: 20, 3: 30, 4: 40}, healthyAfter: true, at: time.Unix(0, 0)}
}

func (c *upgradeCluster) walk() *walk {
	return &walk{
		read: func() (*ops.Status, map[uint32]uint64) {
			c.reads++
			st := &ops.Status{State: ops.Healthy, Name: "Healthy", Groups: []ops.GroupStatus{{Leader: 1}}}
			runs := map[uint32]uint64{}
			for id, run := range c.runs {
				st.Nodes = append(st.Nodes, ops.NodeStatus{Node: id, Read: true})
				runs[id] = run
			}
			switch {
			case c.down > 0:
				c.down--
				delete(runs, c.restarted[len(c.restarted)-1])
				st.State, st.Name = ops.Degraded, "Degraded"
			case c.degraded > 0:
				c.degraded--
				st.State, st.Name = ops.Degraded, "Degraded"
			default:
				c.healthyAfter = true
			}
			if c.pauseAt != 0 && len(c.restarted) == c.pauseAt {
				c.state.Paused = true
			}
			return st, runs
		},
		restart: func(n ops.NodeStatus) error {
			if !c.healthyAfter {
				c.t.Fatalf("node %d restarted before status read Healthy with node %d back", n.Node, c.restarted[len(c.restarted)-1])
			}
			c.restarted = append(c.restarted, n.Node)
			c.runs[n.Node]++
			c.down, c.degraded, c.healthyAfter = c.rng.IntN(4), c.rng.IntN(4), false
			return nil
		},
		export: func() error {
			c.exports = append(c.exports, uint32(len(c.restarted)))
			return nil
		},
		state: func() upgradeState { return c.state },
		save:  func(s upgradeState) error { c.state = s; return nil },
		sleep: func(d time.Duration) { c.at = c.at.Add(d) },
		now:   func() time.Time { return c.at },
		out:   io.Discard,
		poll:  time.Second,
		limit: time.Hour,
	}
}

// The walk restarts one node at a time, the control-plane leader last, starting only from Healthy
// and taking the next node only once the last answers under a new run and status reads Healthy;
// it takes a verified export before the first node only, leaves skipped nodes alone, stops before
// its next node when paused and continues from there on resume, and a dry run restarts nothing.
func TestUpgradeTakesTheNextNodeOnlyWhenHealthy(t *testing.T) {
	seeds.Run(t, 1, 50, func(seed uint64) {
		c := newUpgradeCluster(t, seed)
		if err := c.walk().run(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) || !slices.Equal(c.exports, []uint32{0}) || len(c.state.Done) != 0 {
			t.Fatalf("seed %d: restarted %v, exported before %v nodes, left %+v", seed, c.restarted, c.exports, c.state)
		}
	})
	t.Run("NotFromDegraded", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		c.degraded = 1
		if err := c.walk().run(); err == nil || !strings.Contains(err.Error(), "only from Healthy") || len(c.restarted)+len(c.exports) != 0 {
			t.Fatalf("a walk from Degraded: %v, restarted %v", err, c.restarted)
		}
	})
	t.Run("ExportFails", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		w.export = func() error { return errors.New("verification failed") }
		if err := w.run(); err == nil || len(c.restarted) != 0 {
			t.Fatalf("a failed export: %v, restarted %v", err, c.restarted)
		}
	})
	t.Run("NeverBack", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		w.restart = func(n ops.NodeStatus) error { c.restarted = append(c.restarted, n.Node); return nil }
		if err := w.run(); err == nil || !strings.Contains(err.Error(), "not answered under a new run") || len(c.restarted) != 1 {
			t.Fatalf("a node that never came back: %v, restarted %v", err, c.restarted)
		}
	})
	t.Run("SkipPauseResume", func(t *testing.T) {
		c := newUpgradeCluster(t, 3)
		c.pauseAt = 1
		w := c.walk()
		w.skip = []uint32{3}
		if err := w.run(); !errors.Is(err, errPaused) || !slices.Equal(c.restarted, []uint32{2}) {
			t.Fatalf("paused after the first node: %v, restarted %v", err, c.restarted)
		}
		if err := w.run(); err == nil || !strings.Contains(err.Error(), "--resume") {
			t.Fatalf("a run of a paused walk: %v", err)
		}
		c.state.Paused, c.pauseAt = false, 0
		if err := w.run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 4, 1}) || len(c.exports) != 1 {
			t.Fatalf("resumed: %v, restarted %v, exports %v", err, c.restarted, c.exports)
		}
	})
	t.Run("DryRun", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		w.dry = true
		var out strings.Builder
		w.out = &out
		if err := w.run(); err != nil || len(c.restarted)+len(c.exports) != 0 || !strings.Contains(out.String(), "4. node-1") {
			t.Fatalf("a dry run: %v, restarted %v, printed %q", err, c.restarted, out.String())
		}
	})
}
