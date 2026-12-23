package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A device that opens but has no blocks, as an empty file or a LUN of size 0, is one failed device: the node's other disk
// comes up and the leader hears that this one failed.
func TestADeviceOfNoBlocksFailsAloneAndLeavesTheNodeRunning(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, none := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-empty")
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

// A drive with data that shows no blocks as its node starts is reported failed with its size, and is back as the same disk
// at the node's next start.
func TestADriveThatShowedNoBlocksIsBackAtTheNextStart(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b, away := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b"), filepath.Join(dir, "away")
	device(t, a, false)
	device(t, b, false)
	t.Cleanup(func() { _ = os.Remove(away) })
	adminPort := freeBase(t, 1)
	args := fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -admin 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, freeBase(t, 3), adminPort, a, b)
	// comesUp starts the node, waits for up of its disks and, with one failed, for its reason, then kills the node.
	comesUp := func(what string, up int, reason string) {
		t.Helper()
		var out output
		node := startNode(t, args, &out)
		said := ""
		if !within(30*time.Second, func() bool {
			if !onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == up }) {
				return false
			}
			if reason != "" {
				_, said = admin(p, "disk", "failed", "-nodes", fmt.Sprintf("127.0.0.1:%d", adminPort))
			}
			return strings.Contains(said, reason)
		}) {
			t.Fatalf("%s: not %d disks up; disk failed says:\n%s\nthe node said:\n%s", what, up, said, out.String())
		}
		_ = node.Process.Signal(syscall.SIGKILL)
		_ = node.Wait()
	}
	comesUp("two good drives", 2, "")
	if err := os.Rename(b, away); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	comesUp("one drive shows no blocks", 1, "not one or more whole blocks: 0 bytes")
	if err := os.Rename(away, b); err != nil {
		t.Fatal(err)
	}
	comesUp("the drive shows its size again", 2, "")
	if n := onCtl(t, p, func(_ *core.Context, c *meta.Control) int { return len(c.Disks()) }); n != 2 {
		t.Fatalf("the drive is back as another disk: %d disks known, want 2", n)
	}
}
