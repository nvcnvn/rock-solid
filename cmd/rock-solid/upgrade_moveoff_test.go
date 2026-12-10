package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// The walk restarts a node it marks only once the node leads no group: each node's metadata group
// moves its leader off the node a few reads after its mark, and a restart while the last read
// showed the node leading fails the test. A group that never moves holds the walk moveOffWait,
// then the node restarts all the same and the walk says which groups were left.
func TestUpgradeRestartsAMarkedNodeOnceItLeadsNoGroup(t *testing.T) {
	for _, stuck := range []uint32{0, 3} {
		c := newUpgradeCluster(t, 1)
		w := c.walk()
		var out bytes.Buffer
		w.out = &out
		at := map[uint64]uint32{11: 1, 12: 2, 13: 3}
		ctlAt := uint32(0)
		markedReads := 0
		read, restart := w.read, w.restart
		w.read = func() (*ops.Status, map[uint32]uint64) {
			st, runs := read()
			if c.marked != 0 && c.marked != stuck {
				if markedReads++; markedReads > 2 {
					for g, n := range at {
						if n == c.marked {
							at[g] = n%3 + 1
						}
					}
					if c.marked == c.leader {
						ctlAt = 4
					}
				}
			} else {
				markedReads = 0
			}
			if ctlAt != 0 {
				st.Groups[0].Leader, st.Groups[0].Replicas = 8, append(st.Groups[0].Replicas, ops.GroupReplica{ID: 8, Node: ctlAt})
			}
			for g := uint64(11); g <= 13; g++ {
				st.Groups = append(st.Groups, ops.GroupStatus{Group: g, Replicas: []ops.GroupReplica{{ID: 1, Node: 1}, {ID: 2, Node: 2}, {ID: 3, Node: 3}}, Leader: uint64(at[g])})
			}
			return st, runs
		}
		w.restart = func(n ops.NodeStatus) error {
			for g, l := range at {
				if l == n.Node && n.Node != stuck {
					t.Fatalf("stuck %d: node %d restarted while it leads group %d", stuck, n.Node, g)
				}
			}
			return restart(n)
		}
		start := c.at
		if err := w.run(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(c.restarted, []uint32{2, 3, 4, 1}) || !strings.Contains(out.String(), "node-2 handed the leadership of group 12 to node-3") ||
			!strings.Contains(out.String(), "node-1 handed the leadership of the control plane to node-4") {
			t.Fatalf("stuck %d: restarted %v, said\n%s", stuck, c.restarted, out.String())
		}
		left := strings.Contains(out.String(), "node-3 still leads group 12, group 13 after 30s")
		if left != (stuck == 3) || stuck == 3 && c.at.Sub(start) < moveOffWait {
			t.Fatalf("stuck %d: said\n%s", stuck, out.String())
		}
	}
}

// A group mid-election once the marked node no longer leads it, its leader unknown, is not said
// to have gone to node-0.
func TestMovedOffNamesNoNodeZero(t *testing.T) {
	rs := []ops.GroupReplica{{ID: 1, Node: 1}, {ID: 2, Node: 2}, {ID: 3, Node: 3}}
	was := &ops.Status{Groups: []ops.GroupStatus{{Group: 12, Replicas: rs, Leader: 2}}}
	var out bytes.Buffer
	at := time.Unix(0, 0)
	w := &walk{out: &out, now: func() time.Time { return at }, sleep: func(d time.Duration) { at = at.Add(d) }, poll: time.Second,
		read: func() (*ops.Status, map[uint32]uint64) {
			return &ops.Status{Groups: []ops.GroupStatus{{Group: 12, Replicas: rs, Leader: 0}}}, nil
		}}
	w.movedOff(was, 2, at.Add(moveOffWait))
	if strings.Contains(out.String(), "node-0") {
		t.Fatalf("said %q", out.String())
	}
}
