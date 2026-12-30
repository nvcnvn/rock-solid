package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

func checkedStatus(commit uint64, checks ...[2]uint64) *ops.Status {
	g := ops.GroupStatus{Group: 12}
	for i, k := range checks {
		id := uint64(i) + 1
		g.Voters = append(g.Voters, ops.Voter{ID: id, Node: uint32(id)})
		g.Replicas = append(g.Replicas, ops.GroupReplica{ID: id, Node: uint32(id), Commit: commit, Checks: true, CheckIndex: k[0], CheckHash: k[1]})
	}
	return &ops.Status{State: ops.Healthy, Name: "Healthy", Map: ops.MapSource{From: "leader"}, Groups: []ops.GroupStatus{g}}
}

// comparedOver runs the wait for node's comparison over reads, the last read again once they run
// out.
func comparedOver(node uint32, reads ...*ops.Status) (said string, took time.Duration, err error) {
	var out bytes.Buffer
	at := time.Unix(0, 0)
	w := &walk{out: &out, now: func() time.Time { return at }, sleep: func(d time.Duration) { at = at.Add(d) }, poll: time.Second, limit: time.Minute,
		read: func() (*ops.Status, map[uint32]uint64) {
			st := reads[0]
			if len(reads) > 1 {
				reads = reads[1:]
			}
			return st, nil
		}}
	err = w.compared(node)
	return out.String(), at.Sub(time.Unix(0, 0)), err
}

// The walk leaves a node once the voters of each of its groups hashed one entry past the restart
// alike: not on the hashes of a marker the restarted process's log held at its start, nor while a
// voter has none.
func TestUpgradeWaitsForTheReplicaComparison(t *testing.T) {
	old := checkedStatus(120, [2]uint64{100, 5}, [2]uint64{100, 5}, [2]uint64{100, 5})
	old.Groups[0].Replicas[1].CheckReplayed = true
	some := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{100, 5}, [2]uint64{110, 7})
	all := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 7}, [2]uint64{110, 7})
	said, took, err := comparedOver(2, old, some, some, all)
	if err != nil || took != 3*time.Second || strings.Count(said, "waits for") != 1 ||
		!strings.Contains(said, "group 12 (node-2)") {
		t.Fatalf("%v after %v, said\n%s", err, took, said)
	}
	none := checkedStatus(120, [2]uint64{}, [2]uint64{}, [2]uint64{})
	if said, took, err := comparedOver(2, none, all); err != nil || took != time.Second || !strings.Contains(said, "group 12 (node-1, node-2, node-3)") {
		t.Fatalf("before any marker: %v after %v, said %q", err, took, said)
	}
	other := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 7}, [2]uint64{110, 7})
	other.Groups[0].Replicas[0].CheckReplayed = true
	if _, took, err := comparedOver(2, other); err != nil || took != 0 {
		t.Fatalf("a voter restarted before node-2 replayed the marker node-2 took as new: %v after %v", err, took)
	}
	if said, took, err := comparedOver(4, old); err != nil || took != 0 || said != "" {
		t.Fatalf("a node that holds no group: %v after %v, said %q", err, took, said)
	}
}

// A read that no control-plane voter answers names no storage group, so it shows no comparison.
func TestUpgradeTakesNoReadWithoutTheControlPlaneForAComparison(t *testing.T) {
	none := checkedStatus(120, [2]uint64{}, [2]uint64{}, [2]uint64{})
	all := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 7}, [2]uint64{110, 7})
	for _, from := range []string{"none", "table"} {
		blind := &ops.Status{State: ops.Unavailable, Map: ops.MapSource{From: from}, Groups: []ops.GroupStatus{{Control: true}}}
		if said, took, err := comparedOver(2, blind, none, all); err != nil || took != 2*time.Second || !strings.Contains(said, "no control-plane voter") {
			t.Fatalf("map from %s: %v after %v, said %q", from, err, took, said)
		}
	}
	voter := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 7}, [2]uint64{110, 7})
	voter.Map.From = "voter"
	if _, took, err := comparedOver(2, voter); err != nil || took != 0 {
		t.Fatalf("a read of a voter that does not lead: %v after %v", err, took)
	}
}

// A voter on a build from before the hashes were reported is no reason to hold the walk: its group
// is named as not compared, and the others are waited for.
func TestUpgradeNamesAGroupItCannotCompare(t *testing.T) {
	st := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{}, [2]uint64{})
	st.Groups[0].Replicas[2].Checks = false
	said, took, err := comparedOver(1, st)
	if err != nil || took != 0 || !strings.Contains(said, "reports no hash: group 12 (node-3)") || strings.Contains(said, "agree") {
		t.Fatalf("%v after %v, said %q", err, took, said)
	}
}

// A comparison that never finishes stops the walk at its limit, naming the group and the voter.
func TestUpgradeStopsOnAComparisonThatNeverFinishes(t *testing.T) {
	unread := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 7}, [2]uint64{110, 7})
	unread.Groups[0].Replicas = unread.Groups[0].Replicas[:2]
	_, took, err := comparedOver(2, unread)
	if err == nil || took != time.Minute || !strings.Contains(err.Error(), "group 12 (node-3)") || !strings.Contains(err.Error(), "--resume") {
		t.Fatalf("%v after %v", err, took)
	}
}

// Replicas that differ stop the walk at once, before the node reads Healthy too: the control plane
// replaces the replica a comparison halts, and status then reads Healthy with the fault forgotten.
func TestUpgradeStopsWhereReplicasDiffer(t *testing.T) {
	bad := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{110, 8}, [2]uint64{110, 7})
	good := checkedStatus(120, [2]uint64{130, 7}, [2]uint64{130, 7}, [2]uint64{130, 7})
	want := "group 12 on node-1 and node-2 differ at entry 110"
	if _, took, err := comparedOver(2, bad, good); err == nil || took != 0 || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "follow \"Two copies differ\" in the upgrade guide") {
		t.Fatalf("%v after %v", err, took)
	}
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	read, n := w.read, 0
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		if len(c.restarted) == 1 {
			if n++; n == 1 {
				st.State, st.Groups = ops.Degraded, append(st.Groups, bad.Groups...)
			}
		}
		return st, runs
	}
	if err := w.run(); err == nil || !strings.Contains(err.Error(), want) || !slices.Equal(c.restarted, []uint32{2}) {
		t.Fatalf("the walk: %v, restarted %v", err, c.restarted)
	}
}

// A marker of consistency_interval can commit after the read before the restart and before the restart
// itself, while the walk marks the node and waits for its leaderships to move. The restarted process
// applies it again out of its log, so every voter shows one hash: the walk still waits for the next marker.
func TestUpgradeTakesNoMarkerFromBeforeTheRestart(t *testing.T) {
	for seed := uint64(1); seed <= 20; seed++ {
		c := newUpgradeCluster(t, seed)
		w := c.walk()
		mark := w.mark
		w.mark = func(node uint32, end bool) error {
			if !end {
				c.commit++
				c.checked = c.commit
			}
			return mark(node, end)
		}
		if err := w.run(); err != nil {
			t.Fatal(err)
		}
	}
}

// A replica that stopped reports no hash and is no older build's: the walk waits for it and says so.
func TestUpgradeWaitsForAStoppedReplica(t *testing.T) {
	st := checkedStatus(120, [2]uint64{110, 7}, [2]uint64{}, [2]uint64{110, 7})
	if said, took, err := comparedOver(2, st); err == nil || took != time.Minute || !strings.Contains(err.Error(), "group 12 (node-2)") || strings.Contains(said, "reports no hash") {
		t.Fatalf("%v after %v, said %q", err, took, said)
	}
}
