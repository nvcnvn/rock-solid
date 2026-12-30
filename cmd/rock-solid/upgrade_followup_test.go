package main

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// Review upgradewalk, follow-up: a restart that fails before stopping anything, such as a pod
// delete that selects no pod, leaves the node under the walk's maintenance mark, so its PGs write
// to fewer copies and status reads Degraded, refusing --resume, until the mark's deadline (--wait)
// or a manual end.
func TestUpgradeEndsTheMarkOfANodeItDidNotRestart(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	w.restart = func(n ops.NodeStatus) error { return errors.New("no pod is labelled rock-solid.io/node=2") }
	if err := w.run(); err == nil || c.marked != 0 {
		t.Fatalf("a restart that failed: %v, node %d left marked", err, c.marked)
	}
}

// Review upgradewalk, nit: a walk stopped among the client pods saves the Kubernetes nodes it
// rolled, and --resume rolls only the others.
func TestUpgradeResumesTheClientPodsItDidNotRoll(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.clients = []string{"worker-a", "worker-b"}
	w := c.walk()
	roll := w.roll
	w.roll = func(k, app string) error {
		if k == "worker-b" {
			return errors.New("kubectl: timeout")
		}
		return roll(k, app)
	}
	if err := w.run(); err == nil || !slices.Equal(c.state.Rolled, []string{"worker-a"}) {
		t.Fatalf("stopped at worker-b: %v, state %+v", err, c.state)
	}
	w.roll, w.resume, c.events = roll, true, nil
	if err := w.run(); err != nil || !slices.Equal(c.events, []string{"rock-solid-mounter worker-b", "rock-solid-csi-node worker-b"}) {
		t.Fatalf("resumed: %v, events %q", err, c.events)
	}
}

// A walk killed while its node is under the maintenance mark leaves the mark, under which status reads Degraded: the next
// walk, resumed or started over, ends it and goes on, and restarts that node again.
func TestAWalkKilledUnderItsMarkIsFollowedByAnother(t *testing.T) {
	for _, resume := range []bool{true, false} {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		restart := w.restart
		w.restart = func(n ops.NodeStatus) error {
			if err := restart(n); err != nil || n.Node != 3 {
				return err
			}
			panic("killed")
		}
		func() {
			defer func() { _ = recover() }()
			_ = w.run()
		}()
		if c.marked != 3 {
			t.Fatalf("node %d is marked, want 3", c.marked)
		}
		c.down, c.hashing = 0, 0
		next := c.walk()
		next.resume, c.restarted = resume, []uint32{3}
		want := []uint32{3, 3, 4, 1}
		if !resume {
			want = []uint32{3, 2, 3, 4, 1}
		}
		if err := next.run(); err != nil || !slices.Equal(c.restarted, want) || c.marked != 0 {
			t.Fatalf("resume %v: %v, restarted %v, node %d marked", resume, err, c.restarted, c.marked)
		}
	}
}

// A walk killed once it deleted a node plugin pod leaves that pod starting: the resumed walk deletes the node's mounter pod
// only once the plugin runs again, or neither would hold the node's mounts.
func TestAResumedWalkNeverRestartsANodesTwoClientPodsTogether(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.clients, c.state = []string{"worker-a"}, upgradeState{Done: []uint32{1, 2, 3, 4}, Walking: true}
	w := c.walk()
	starting, up := 5, time.Time{}
	w.resume = true
	w.rolled = func(k, app string) bool {
		if app == csiNodeApp && starting > 0 {
			starting--
			return false
		}
		if app == csiNodeApp && up.IsZero() {
			up = c.at
		}
		return c.pending == 0
	}
	roll := w.roll
	w.roll = func(k, app string) error {
		if app == mounterApp && (up.IsZero() || c.at.Sub(up) < w.poll) {
			t.Fatalf("the mounter restarted at %v, the plugin was first seen running at %v", c.at, up)
		}
		return roll(k, app)
	}
	if err := w.run(); err != nil || !slices.Equal(c.events, []string{"rock-solid-mounter worker-a", "rock-solid-csi-node worker-a"}) {
		t.Fatalf("resumed: %v, events %q", err, c.events)
	}
}

// The leader of the release before may keep no maintenance mark on a voter with no disk, and refuses it as a node with none:
// the walk restarts that voter without one rather than stop, and a node with a disk never.
func TestUpgradeFromALeaderThatMarksNoDisklessVoter(t *testing.T) {
	for _, refused := range []uint32{4, 3} {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		mark, restart := w.mark, w.restart
		w.mark = func(node uint32, end bool) error {
			if node == refused {
				return fmt.Errorf("node %d: %w", node, meta.ErrUnknownNode)
			}
			return mark(node, end)
		}
		w.restart = func(n ops.NodeStatus) error {
			if n.Node == refused {
				c.marked = refused
				defer func() { c.marked = 0 }()
			}
			return restart(n)
		}
		err := w.run()
		if refused == 3 {
			if err == nil || slices.Contains(c.restarted, 3) {
				t.Fatalf("a refused mark on a node with a disk: %v, restarted %v", err, c.restarted)
			}
			continue
		}
		if err != nil || !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) || c.state.Marked != 0 {
			t.Fatalf("%v, restarted %v, state %+v", err, c.restarted, c.state)
		}
	}
}

// A voter back within seconds reads up, then for a few reads short, once the leader counted it silent: the walk waits that out
// before its next node, and stops where it lasts.
func TestUpgradeWaitsOutAVoterReadShortAfterHealthy(t *testing.T) {
	for _, short := range []int{3, 1000} {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		read, left := w.read, short
		w.read = func() (*ops.Status, map[uint32]uint64) {
			st, runs := read()
			if len(c.restarted) == 1 && c.healthyAfter && c.hashing == 0 && c.marked == 0 && left > 0 {
				if left--; left < short-1 {
					st.State, st.Name = ops.Degraded, "Degraded"
				}
			}
			return st, runs
		}
		err := w.run()
		if short == 3 && (err != nil || len(c.restarted) != 4) || short == 1000 && (err == nil || len(c.restarted) != 1) {
			t.Fatalf("short for %d reads: %v, restarted %v", short, err, c.restarted)
		}
	}
}
