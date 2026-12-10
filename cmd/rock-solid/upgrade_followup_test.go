package main

import (
	"errors"
	"slices"
	"testing"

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
