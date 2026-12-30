package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	w.rolled = func(k, app string) (bool, bool) {
		if app == csiNodeApp && starting > 0 {
			starting--
			return false, false
		}
		if app == csiNodeApp && up.IsZero() {
			up = c.at
		}
		return c.pending == 0, false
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

// --pause from another terminal may land while the walk asks the leader to end a mark: the walk stops before its next node.
func TestAPauseWhileAMarkEndsStopsTheWalk(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	mark := w.mark
	w.mark = func(node uint32, end bool) error {
		c.state.Paused = c.state.Paused || end
		return mark(node, end)
	}
	if err := w.run(); !errors.Is(err, errPaused) || !slices.Equal(c.restarted, []uint32{2}) {
		t.Fatalf("paused as node 2's mark ended: %v, restarted %v", err, c.restarted)
	}
}

// Two writers of the progress file, as a walk and a --pause are, never undo each other's change.
func TestUpgradeProgressKeepsBothWritersChanges(t *testing.T) {
	f := upgradeFiles{path: filepath.Join(t.TempDir(), "c.upgrade.json")}
	var g sync.WaitGroup
	for i := range uint32(2) {
		g.Go(func() {
			for n := range uint32(100) {
				if err := f.update(func(s *upgradeState) { s.Walking, s.Done = true, append(s.Done, 2*n+i) }); err != nil {
					t.Error(err)
				}
			}
		})
	}
	g.Wait()
	if n := len(f.state().Done); n != 200 {
		t.Fatalf("%d of 200 changes are kept", n)
	}
}

// The next walk ends the mark an earlier one left only while the audit log's newest maintenance entry of that node is that walk's:
// never an operator's, after a mark the leader refused, one that ran out, or one the operator took over.
func TestUpgradeNeverEndsAnOperatorsMark(t *testing.T) {
	own := ops.AuditRecord{At: 7, Command: "upgrade", Args: "maintenance node-3"}
	for name, x := range map[string]struct {
		log  []ops.AuditRecord
		ends bool
	}{
		"its own":           {[]ops.AuditRecord{own}, true},
		"another node's":    {[]ops.AuditRecord{own, {At: 9, Command: "node maintenance", Args: "2 -for 30m"}}, true},
		"refused":           {nil, false},
		"another walk's":    {[]ops.AuditRecord{own, {At: 9, Command: "upgrade", Args: "maintenance node-3"}}, false},
		"ended":             {[]ops.AuditRecord{own, {At: 8, Command: "upgrade", Args: "maintenance -end node-3"}}, false},
		"the operator's":    {[]ops.AuditRecord{own, {At: 9, Command: "node maintenance", Args: "3 -for 8h"}}, false},
		"the operator's -f": {[]ops.AuditRecord{own, {At: 9, Command: "node maintenance", Args: "-for 8h 3"}}, false},
	} {
		c := newUpgradeCluster(t, 1)
		c.state, c.marked, c.audit = upgradeState{Done: []uint32{2}, Marked: 3, MarkedAt: 7, Walking: true}, 3, x.log
		err := c.walk().run()
		if ended := c.marked != 3; ended != x.ends || x.ends != (err == nil) || !x.ends && len(c.restarted) != 0 {
			t.Errorf("%s: the mark ended: %v, want %v; restarted %v: %v", name, ended, x.ends, c.restarted, err)
		}
	}
}

// A marked node that is still down keeps its mark and stops the next walk, although status reads Healthy for seconds after a stop.
func TestUpgradeWaitsForTheNodeAWalkLeftMarked(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state, c.audit = upgradeState{Marked: 3, MarkedAt: 7, Walking: true}, []ops.AuditRecord{{At: 7, Command: "upgrade", Args: "maintenance node-3"}}
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		unanswer(st, runs, 3)
		return st, runs
	}
	var no walkRefusal
	if err := w.run(); !errors.As(err, &no) || len(c.restarted) != 0 || c.state.Marked != 3 {
		t.Fatalf("%v, restarted %v, state %+v", err, c.restarted, c.state)
	}
}

// A voter that stopped by itself still reads up, and status Healthy, for seconds: the walk stops no other node meanwhile, goes on
// once it answers, and else stops, naming it.
func TestUpgradeStopsNoNodeWhileAnotherIsSilent(t *testing.T) {
	for _, reads := range []int{5, 1000} {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		read, left := w.read, reads
		w.read = func() (*ops.Status, map[uint32]uint64) {
			st, runs := read()
			if left > 0 {
				left--
				unanswer(st, runs, 4)
			}
			return st, runs
		}
		restart := w.restart
		w.restart = func(n ops.NodeStatus) error {
			if left > 0 {
				t.Errorf("node %d restarted while node 4 is silent", n.Node)
			}
			return restart(n)
		}
		if err := w.run(); (reads == 5) != (err == nil) || err != nil && !strings.Contains(err.Error(), "node-4 did not answer") {
			t.Errorf("silent for %d reads: %v, restarted %v", reads, err, c.restarted)
		}
	}
}

// A walk refused before its first node keeps a pause that came meanwhile, as during its export.
func TestARefusedWalkKeepsAPauseMadeMeanwhile(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	w.export = func() error { c.state.Paused = true; return errors.New("no room") }
	var no walkRefusal
	if err := w.run(); !errors.As(err, &no) || !c.state.Paused {
		t.Fatalf("%v, state %+v", err, c.state)
	}
}

// The facts a node serves may be older than the mark a walk took just before it was killed: the next walk reads once more.
func TestUpgradeReadsAgainForAYoungMark(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state, c.marked, c.audit = upgradeState{Marked: 3, MarkedAt: 7, Walking: true}, 3, []ops.AuditRecord{{At: 7, Command: "upgrade", Args: "maintenance node-3"}}
	w := c.walk()
	read, first := w.read, true
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		if first {
			first, st.Groups[0].AuditLog = false, nil
		}
		return st, runs
	}
	if err := w.run(); err != nil || c.marked != 0 {
		t.Fatalf("%v, node %d marked", err, c.marked)
	}
}

// A voter replaced since a walk left it marked never answers again and is no voter: the next walk goes on without it.
func TestUpgradePassesAMarkedVoterThatWasReplaced(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state, c.audit = upgradeState{Marked: 9, MarkedAt: 7, Walking: true}, []ops.AuditRecord{{At: 7, Command: "upgrade", Args: "maintenance node-9"}}
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		st.Nodes = append(st.Nodes, ops.NodeStatus{Node: 9})
		return st, runs
	}
	if err := w.run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) {
		t.Fatalf("%v, restarted %v", err, c.restarted)
	}
}
