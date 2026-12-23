package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A device that opens but has no blocks, as an empty file or a LUN of size 0, is one failed device: the node's other disk
// comes up and the leader hears that this one failed.
func TestReviewADeviceOfNoBlocksFailsAloneAndLeavesTheNodeRunning(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, none := filepath.Join(dir, "review-dev-a"), filepath.Join(dir, "review-dev-empty")
	device(t, a, false)
	if err := os.WriteFile(none, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, freeBase(t, 3), a, none), &out)
	if !within(30*time.Second, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool {
			return c != nil && len(upDisks(c, 2)) == 1 && slices.Contains(c.FailedDevices(), meta.FailedDevice{Node: 2, Device: deviceID(none)})
		})
	}) {
		t.Fatalf("the good disk never came up beside a failed empty one; the node said:\n%s", out.String())
	}
}
