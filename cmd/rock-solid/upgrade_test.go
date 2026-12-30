package main

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// upgradeCluster is a cluster a walk reads and restarts: a restarted node answers no read for a
// seeded few, under a new run after, and status reads Degraded for a seeded few more, as does a
// restarted client pod, which runs again after a seeded few reads. Node 4 holds no disk, so the
// cluster map names it with no mark; it is a control-plane voter, whose mark the leader alone holds.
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
	// leader is the control-plane leader, moveTo the node it moves to once the first node restarted.
	leader, moveTo uint32
	// marked is the node under the maintenance mark, 0 for none; events the marks, restarts and
	// client pod restarts in order.
	marked  uint32
	audit   []ops.AuditRecord
	events  []string
	clients []string
	pending int
	// commit is what every group committed, checked the marker its voters hashed, held what the last
	// node restarted held as it stopped, and hashing the reads until its groups hash a marker past that.
	commit, checked, held uint64
	hashing               int
	// unsafe is a node safe-to-stop answers no for: it holds a PG's last clean copy.
	unsafe uint32
}

// unanswer takes node's answer out of a read.
func unanswer(st *ops.Status, runs map[uint32]uint64, node uint32) {
	delete(runs, node)
	for i := range st.Nodes {
		if st.Nodes[i].Node == node {
			st.Nodes[i].Read = false
		}
	}
}

func newUpgradeCluster(t *testing.T, seed uint64) *upgradeCluster {
	return &upgradeCluster{t: t, rng: rand.New(rand.NewPCG(seed, seed)), runs: map[uint32]uint64{1: 10, 2: 20, 3: 30, 4: 40}, healthyAfter: true, at: time.Unix(0, 0), leader: 1}
}

func (c *upgradeCluster) walk() *walk {
	return &walk{
		read: func() (*ops.Status, map[uint32]uint64) {
			c.reads++
			if c.hashing > 0 {
				if c.hashing--; c.hashing == 0 {
					c.commit++
					c.checked = c.commit
				}
			}
			st := &ops.Status{State: ops.Healthy, Name: "Healthy", Map: ops.MapSource{From: "leader"}, Groups: []ops.GroupStatus{{Group: 1, Control: true, Leader: 7, Voters: []ops.Voter{{ID: 7, Node: c.leader}, {ID: 8, Node: 4}}},
				{Group: 2, Voters: []ops.Voter{{ID: 1, Node: 1}, {ID: 2, Node: 2}, {ID: 3, Node: 3}}}}}
			for i := range st.Groups {
				for _, v := range st.Groups[i].Voters {
					st.Groups[i].Replicas = append(st.Groups[i].Replicas, ops.GroupReplica{ID: v.ID, Node: v.Node, Commit: c.commit, Checks: true, CheckIndex: c.checked,
						CheckReplayed: len(c.restarted) > 0 && v.Node == c.restarted[len(c.restarted)-1] && c.checked <= c.held})
				}
			}
			st.Groups[0].AuditLog = slices.Clone(c.audit)
			runs := map[uint32]uint64{}
			for id, run := range c.runs {
				n := ops.NodeStatus{Node: id, Read: true, Mark: "up"}
				if id == 4 {
					n.Mark = ""
				}
				st.Nodes = append(st.Nodes, n)
				runs[id] = run
			}
			if c.unsafe != 0 {
				st.PGs = []ops.PGStatus{{Known: true, Members: []ops.PGMember{{Node: c.unsafe, Mark: "up"}}}}
			}
			switch {
			case c.down > 0:
				c.down--
				unanswer(st, runs, c.restarted[len(c.restarted)-1])
				st.State, st.Name = ops.Degraded, "Degraded"
			case c.degraded > 0, c.marked != 0:
				c.degraded = max(c.degraded-1, 0)
				st.State, st.Name = ops.Degraded, "Degraded"
			case c.pending > 0:
				c.pending--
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
			if c.hashing > 0 {
				c.t.Fatalf("node %d restarted before the voters of node %d's groups hashed their states", n.Node, c.restarted[len(c.restarted)-1])
			}
			if want := n.Node; want <= 4 && c.marked != want || want > 4 && c.marked != 0 {
				c.t.Fatalf("node %d restarted under the mark of node %d", n.Node, c.marked)
			}
			c.restarted = append(c.restarted, n.Node)
			c.events = append(c.events, fmt.Sprintf("restart %d", n.Node))
			c.runs[n.Node]++
			c.held, c.hashing = c.commit, 5+c.rng.IntN(20)
			c.down, c.degraded, c.healthyAfter = c.rng.IntN(4), c.rng.IntN(4), false
			if c.moveTo != 0 {
				c.leader, c.moveTo = c.moveTo, 0
			}
			return nil
		},
		mark: func(node uint32, end bool) error {
			switch {
			case !end && c.marked != 0:
				c.t.Fatalf("node %d marked while node %d still is", node, c.marked)
			case end && c.marked != node:
				c.t.Fatalf("the mark of node %d ended, node %d marked", node, c.marked)
			case end:
				c.marked = 0
				c.events = append(c.events, fmt.Sprintf("end %d", node))
			default:
				c.marked = node
				c.events = append(c.events, fmt.Sprintf("mark %d", node))
			}
			c.audit = append(c.audit, ops.AuditRecord{At: c.state.MarkedAt, Command: "upgrade", Args: markArgs(node, end)})
			return nil
		},
		clients: func() ([]string, error) { return c.clients, nil },
		roll: func(k, app string) error {
			if !c.healthyAfter {
				c.t.Fatalf("%s on %s restarted before status read Healthy", app, k)
			}
			c.events = append(c.events, app+" "+k)
			c.pending, c.healthyAfter = c.rng.IntN(4), false
			return nil
		},
		rolled: func(k, app string) (bool, bool) { return c.pending == 0, true },
		export: func() error {
			c.exports = append(c.exports, uint32(len(c.restarted)))
			return nil
		},
		state:  func() upgradeState { return c.state },
		update: func(change func(*upgradeState)) error { change(&c.state); return nil },
		sleep:  func(d time.Duration) { c.at = c.at.Add(d) },
		now:    func() time.Time { return c.at },
		out:    io.Discard,
		poll:   time.Second,
		limit:  time.Hour,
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
	t.Run("MarksEachNodeAndRollsClientsAfter", func(t *testing.T) {
		seeds.Run(t, 1, 50, func(seed uint64) {
			c := newUpgradeCluster(t, seed)
			c.clients = []string{"worker-a", "worker-b"}
			if err := c.walk().run(); err != nil {
				t.Fatal(err)
			}
			want := []string{"mark 2", "restart 2", "end 2", "mark 3", "restart 3", "end 3", "mark 4", "restart 4", "end 4", "mark 1", "restart 1", "end 1",
				"rock-solid-mounter worker-a", "rock-solid-csi-node worker-a", "rock-solid-mounter worker-b", "rock-solid-csi-node worker-b"}
			if !slices.Equal(c.events, want) || len(c.state.Rolled) != 0 {
				t.Fatalf("seed %d: events %q, left %+v", seed, c.events, c.state)
			}
		})
	})
	t.Run("NotSafeToStop", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		c.unsafe = 3
		if err := c.walk().run(); err == nil || !strings.Contains(err.Error(), "node-3 is not safe to stop") || !slices.Equal(c.restarted, []uint32{2}) || c.marked != 0 {
			t.Fatalf("a node safe-to-stop answers no for: %v, restarted %v, marked %d", err, c.restarted, c.marked)
		}
	})
	t.Run("LeaderMovesMidWalk", func(t *testing.T) {
		c := newUpgradeCluster(t, 1)
		c.moveTo = 3
		if err := c.walk().run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 1, 4, 3}) {
			t.Fatalf("a leader that moved to node 3 after node 2: %v, restarted %v", err, c.restarted)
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
		c.pauseAt, w.resume = 0, true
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

// Review upgrade1, blocker 1: a node the walk's read did not reach, which status still reads as
// Healthy (node_unreached only informs, TestUnreachableIsNotDown), has no run to compare, so its
// old run passes for a new one and the walk takes the next node with it never restarted.
func TestUpgradeWaitsForANewRunOfANodeItDidNotRead(t *testing.T) {
	// The walk's read before node k+2 misses that node, whose restart then does nothing.
	for k := range 2 {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		node := uint32(k + 2)
		read := w.read
		w.read = func() (*ops.Status, map[uint32]uint64) {
			st, runs := read()
			if len(c.restarted) == k {
				delete(runs, node)
				st.Nodes[slices.IndexFunc(st.Nodes, func(n ops.NodeStatus) bool { return n.Node == node })].Read = false
			}
			return st, runs
		}
		restart := w.restart
		w.restart = func(n ops.NodeStatus) error {
			if n.Node == node {
				c.restarted = append(c.restarted, n.Node)
				return nil
			}
			return restart(n)
		}
		if err := w.run(); err == nil || len(c.restarted) > k+1 {
			t.Fatalf("node %d, unread before its restart, never restarts: %v, restarted %v", node, err, c.restarted)
		}
	}
}

// Review upgrade1, blocker 1: an address the read reached no node at is listed with node ID 0, and
// status reads Healthy past it, which no rule names; the walk restarts it first.
func TestUpgradeRestartsNoUnidentifiedAddress(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		st.Nodes = append(st.Nodes, ops.NodeStatus{Addr: "10.0.0.9:9400", Error: "connection refused"})
		return st, runs
	}
	_ = w.run()
	if slices.Contains(c.restarted, 0) {
		t.Fatalf("restarted %v, an address of no known node among them", c.restarted)
	}
}

// Review upgrade1, blocker 3: a walk left stopped by an error is continued silently by the next
// one, perhaps of a later release, which leaves the earlier walk's nodes alone and says every node
// restarted.
func TestUpgradeSaysItContinuesAnEarlierWalk(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state = upgradeState{Done: []uint32{2, 3}}
	w := c.walk()
	var out strings.Builder
	w.out = &out
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "node-2") {
		t.Fatalf("a walk leaving node-2 alone for an earlier walk does not say so:\n%s", out.String())
	}
}

// A second walk beside a running one is refused, and --pause says a walk runs; a paused walk is
// refused without --resume; each exits with its own code.
func TestUpgradeHoldsItsLockAndExitsByOutcome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	args := []string{"--kubectl", "none", "--nodes", "127.0.0.1:1", "--timeout", "10ms", "--restart", "true"}
	var c collector
	c.cluster = "default"
	files := upgradeFiles{path: strings.TrimSuffix(c.savedPath(), ".json") + ".upgrade.json"}
	lock, err := files.lock()
	if err != nil || lock == nil {
		t.Fatalf("lock %v, %v", lock, err)
	}
	var out, errs strings.Builder
	if code := runUpgrade(args, &out, &errs); code != exitUpgradeRefused || !strings.Contains(errs.String(), "another walk is running") {
		t.Fatalf("a walk beside a running one exits %d: %s", code, errs.String())
	}
	if code := runUpgrade([]string{"--pause"}, &out, &errs); code != 0 || !strings.Contains(out.String(), "the running walk stops") {
		t.Fatalf("--pause beside a running walk exits %d: %s", code, out.String())
	}
	lock.Close()
	errs.Reset()
	if code := runUpgrade(args, &out, &errs); code != exitUpgradeRefused || !strings.Contains(errs.String(), "--resume") {
		t.Fatalf("a paused walk run without --resume exits %d: %s", code, errs.String())
	}
	if code := runUpgrade(append(args, "--from", t.TempDir()), &out, &errs); code != ops.ExitUsage {
		t.Fatalf("--from exits %d", code)
	}
}

// With no -ctl, finalize asks the voters the nodes' facts name with a loop address, each once,
// leaving out a voter known only as a peer that dialed.
func TestFinalizeFindsTheVotersInTheFacts(t *testing.T) {
	hosts := []ops.Host{{Node: 10, Addr: "10.0.0.10:7100", Ctl: true}, {Node: 1, Addr: "10.0.0.1:7100"}, {Node: 11, Addr: "10.0.0.11:0", Ctl: true}}
	reads := []ops.Read{{Node: 1, Facts: &ops.Facts{Node: ops.Node{Hosts: hosts}}}, {Node: 2}, {Node: 10, Facts: &ops.Facts{Node: ops.Node{Hosts: hosts[:1]}}}}
	got := factsVoters(reads)
	if len(got) != 1 || got[0].Node != 10 || got[0].Addr.String() != "10.0.0.10:7100" {
		t.Fatalf("voters %+v", got)
	}
}

// A plain run after a walk that stopped with its nodes on two builds starts over, as it says:
// status, which reads the walk's state file as the upgrade in progress (status.go's input, the file
// removed for an empty state), must not hold the new walk back with mixed_releases' Degraded.
// So must a rollback to the previous build, which --resume cannot do, as it skips the nodes the
// stopped walk moved.
func TestUpgradeStartsOverAfterAWalkThatLeftMixedBuilds(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state = upgradeState{Done: []uint32{2}, Walking: true}
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		if fileKept := len(c.state.Done) > 0 || c.state.Paused || c.state.Walking; !fileKept && st.State == ops.Healthy {
			st.State, st.Name, st.Summary = ops.Degraded, "Degraded", "nodes run builds [a b] with no upgrade in progress"
		}
		return st, runs
	}
	if err := w.run(); err != nil {
		t.Fatalf("a plain run after a stopped walk: %v", err)
	}
	if len(c.restarted) != 4 {
		t.Fatalf("restarted %v", c.restarted)
	}
}

// Off --restart the walk deletes a node's pod by its rock-solid.io/node label without waiting, and
// a label that selects no pod fails rather than passing for a restart.
func TestUpgradeDeletesANodesPodByItsLabel(t *testing.T) {
	tmp := t.TempDir()
	calls, kubectl := filepath.Join(tmp, "calls"), filepath.Join(tmp, "kubectl")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\nprintf %s \"$FAKE_DELETED\"\n"
	if err := os.WriteFile(kubectl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DELETED", "pod/rs-storage-2-x7k")
	if err := deletePods(kubectl, "rock-solid.io/node=2"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DELETED", "")
	if err := deletePods(kubectl, "rock-solid.io/node=3"); err == nil || !strings.Contains(err.Error(), "--restart") {
		t.Fatalf("a label selecting no pod: %v", err)
	}
	b, _ := os.ReadFile(calls)
	if got := strings.Split(strings.TrimSpace(string(b)), "\n")[0]; got != "delete pods -A -l rock-solid.io/node=2 --wait=false -o name" {
		t.Fatalf("kubectl %s", got)
	}
}
