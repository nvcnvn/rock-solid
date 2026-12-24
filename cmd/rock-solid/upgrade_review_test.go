package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// Review upgradewalk, blocker 1: a mount daemon is a node with no admin port that dialed the
// control plane, so status lists it unread and still reads Healthy (ops'
// TestAClientNodeTheClusterListsThatDoesNotAnswerIsNamedAsSuch); the walk plans it like a storage
// node and stops there, as it has no run to compare, so on Kubernetes no walk over a cluster with
// a mounted volume gets past it, though rolling the mounter pod is what restarts it.
func TestUpgradeLeavesAMountDaemonToItsMounterPod(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.clients = []string{"worker-a"}
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		st.Nodes = append(st.Nodes, ops.NodeStatus{Node: 20, Kube: "unknown"})
		return st, runs
	}
	if err := w.run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) {
		t.Fatalf("a walk over a cluster with a mounted volume: %v, restarted %v", err, c.restarted)
	}
}

// A storage node whose drives all still format, and so are no disks of the cluster yet, is restarted with the others, with no
// maintenance mark, as the cluster map does not name it: it runs the old release too, and no pod's restart replaces it.
func TestUpgradeRestartsANodeWhoseDrivesAllStillFormat(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.runs[5] = 50
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		for i := range st.Nodes {
			if n := &st.Nodes[i]; n.Node == 5 {
				n.Mark, n.Devices = "", []ops.DeviceStatus{{Path: "/dev/a", State: "formatting"}, {Path: "/dev/b", State: "formatting"}}
			}
		}
		return st, runs
	}
	if err := w.run(); err != nil || !slices.Equal(c.restarted, []uint32{2, 3, 4, 5, 1}) || slices.Contains(c.events, "mark 5") {
		t.Fatalf("a walk with a node that still formats: %v, restarted %v, events %q", err, c.restarted, c.events)
	}
}

// Review upgradewalk, blocker 2: a test that skips unless run as root runs only in
// scripts/fuse-review.sh, which lists each and counts their passes; one left out
// runs nowhere, so its item is ticked on a test no runner ever ran.
func TestFuseReviewRunsEveryRootTest(t *testing.T) {
	script, err := os.ReadFile("../../scripts/fuse-review.sh")
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("*_test.go")
	var root []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, fn := range strings.Split(string(b), "\nfunc ")[1:] {
			if strings.HasPrefix(fn, "Test") && strings.Contains(fn[:strings.Index(fn, "\n}")], "os.Geteuid()"+" != 0") {
				root = append(root, fn[:strings.Index(fn, "(")])
			}
		}
	}
	list := regexp.MustCompile(`(?s)\ntests=\$\(echo ([^)]+)\)\n`).FindSubmatch(script)
	if list == nil {
		t.Fatal("no list of root tests in scripts/fuse-review.sh")
	}
	run := strings.Fields(string(list[1]))
	for _, name := range root {
		if !slices.Contains(run, name) {
			t.Errorf("%s skips unless root and scripts/fuse-review.sh does not run it", name)
		}
	}
}
