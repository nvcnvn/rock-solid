package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// The marked node is still down while the cluster map has it up: a walk started over takes no other node.
func TestAWalkStartedOverWaitsForTheMarkedNode(t *testing.T) {
	for _, marked := range []uint32{3, 0} { // 0: a voter restarted under errNoMark
		c := newUpgradeCluster(t, 1)
		c.state = upgradeState{Done: []uint32{2}, Marked: marked, Walking: true}
		w := c.walk()
		read := w.read
		w.read = func() (*ops.Status, map[uint32]uint64) {
			st, runs := read()
			unanswer(st, runs, 3)
			return st, runs
		}
		err := w.run()
		if err == nil || len(c.restarted) != 0 {
			t.Errorf("state marked %d, node 3 down: the walk restarted %v (%v), and its progress is %+v", marked, c.restarted, err, c.state)
		}
	}
}

// Node 1 stops answering and the cluster map has it up still. If the leader goes on hearing from it, a one-shot status reads
// again and says Healthy; if not, it does not, whether the map has it down by then or not. A watch says the same of its reads.
func TestStatusIsHealthyWithoutANodeOnlyIfTheLeaderHearsIt(t *testing.T) {
	for _, runs := range []bool{true, false} {
		at := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
		stopped := at
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			age := core.Tick(400_000)
			if !runs {
				age += core.Tick(at.Sub(stopped) / time.Microsecond)
			}
			b, err := json.Marshal(ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: 10, Release: 7, Roles: []string{"control-plane"}, BootUs: core.Tick(at.UnixMicro())},
				Replicas: []ops.Replica{{Group: 1, ID: 1, Leader: 1, Lease: true, Applied: 9}},
				Leader:   &ops.Leader{Disks: []ops.LeaderDisk{{Disk: 1, Mark: "up", HeardAgeUs: age}}},
				Ctl:      &ops.Ctl{Groups: []ops.Group{{Group: 1}}, Disks: []ops.RecordedDisk{{Disk: 1, Node: 1, Up: true}}}})
			if err != nil {
				t.Error(err)
			}
			_, _ = w.Write(b)
		}))
		defer srv.Close()
		slept := time.Duration(0)
		c := collector{cluster: "test", nodes: srv.Listener.Addr().String(), kubectl: "/nonexistent", timeout: time.Second, config: t.TempDir(),
			clock: func() time.Time { return at },
			sleep: func(d time.Duration) { slept += d; at = at.Add(d) }}
		if st := c.collectOnce(); (st.State == ops.Healthy) != runs || slept != ops.Failover {
			t.Errorf("node 1 runs %v: %s after %v, now %+v", runs, st.Name, slept, st.Now)
		}
		c.unanswered = nil
		for i := range 4 {
			st := c.collect()
			if healthy := st.State == ops.Healthy; healthy != (runs && i > 0) {
				t.Errorf("node 1 runs %v: read %d of a watch is %s, now %+v", runs, i, st.Name, st.Now)
			}
			at = at.Add(2 * time.Second)
		}
	}
}

// An operator's mark on a voter with no disk is in status, so the walk starts nothing and leaves the mark.
func TestUpgradeLeavesAnOperatorsMarkOnADisklessVoter(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.marked, c.audit = 4, []ops.AuditRecord{{At: 1, Command: "node maintenance", Args: "4 -for 8h"}}
	var no walkRefusal
	if err := c.walk().run(); !errors.As(err, &no) || len(c.restarted) != 0 || c.marked != 4 {
		t.Fatalf("%v, restarted %v, node %d marked", err, c.restarted, c.marked)
	}
}

// A node --skip names must still answer, as it may be down: the walk stops no other node, and says so and what to do.
func TestASkippedNodeThatDoesNotAnswerStopsTheWalkAndSaysWhatToDo(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	w.skip = []uint32{4}
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		unanswer(st, runs, 4)
		return st, runs
	}
	err := w.run()
	if err == nil || len(c.restarted) != 0 {
		t.Fatalf("%v, restarted %v", err, c.restarted)
	}
	for _, want := range []string{"node-4 did not answer", "--skip only keeps the walk from restarting", "a machine that reaches its admin port", "--resume with the same --skip"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
}

// A client pod with a readiness probe is followed at once by the other, which its readiness allows; one without, of an older
// chart, by a wait. A pod is one that is ready, alone and not going.
func TestTheWalkWaitsBetweenClientPodsOnlyWhereNoProbeTells(t *testing.T) {
	for _, probed := range []bool{true, false} {
		c := newUpgradeCluster(t, 1)
		c.clients, c.state = []string{"worker-a"}, upgradeState{Done: []uint32{1, 2, 3, 4}, Walking: true}
		w := c.walk()
		w.resume = true
		w.rolled = func(string, string) (bool, bool) { return c.pending == 0, probed }
		slept := 0
		sleep, roll := w.sleep, w.roll
		w.sleep = func(d time.Duration) { slept++; sleep(d) }
		var waits []int
		w.roll = func(k, app string) error {
			waits, slept = append(waits, slept), 0
			err := roll(k, app)
			c.pending = 0
			return err
		}
		if err := w.run(); err != nil || len(waits) != 2 || (waits[1] == 0) != probed {
			t.Errorf("probed %v: %v, waits before each pod %v", probed, err, waits)
		}
	}
	for out, want := range map[string][2]bool{
		"True||5": {true, true}, "True||": {true, false}, "False||5": {}, "": {}, "True|2026-12-30T00:00:00Z|5": {}, "True||5\nTrue||5": {false, true}, "False||\nTrue||": {},
	} {
		if ready, probed := podReady(out); ready != want[0] || ready && probed != want[1] {
			t.Errorf("%q: ready %v, probed %v", out, ready, probed)
		}
	}
}

// The first walk from an old build knows its leader's refusal of a mark on a voter with no disk by the text that build has, copied
// here from it: whatever today's error says, the walk restarts the voter without a mark.
func TestTheWalkKnowsAnOldLeadersRefusalByItsOwnWords(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	mark, restart := w.mark, w.restart
	w.mark = func(node uint32, end bool) error {
		if node == 4 {
			return errors.New("meta: the record holds no disk of the node") // f2f35acd9 to fc1d86817, and since
		}
		return mark(node, end)
	}
	w.restart = func(n ops.NodeStatus) error {
		if n.Node == 4 {
			c.marked = 4
			defer func() { c.marked = 0 }()
		}
		return restart(n)
	}
	if err := w.run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) {
		t.Fatalf("%v, restarted %v", err, c.restarted)
	}
}
