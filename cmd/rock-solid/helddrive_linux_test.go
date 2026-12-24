package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// heldLong is longer than a node ever waited for a busy drive before it gave the drive up until its next start.
const heldLong = 4 * time.Second

// holdDrive takes the lock of the drive file at path, as the kernel still holds it for a killed daemon, and returns what lets go of it.
func holdDrive(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() { _ = f.Close() }
}

// A drive that is held as its node starts joins once it is let go, with no restart; meanwhile the node's other drive serves,
// status names the drive held, and the leader never hears that it failed.
func TestADriveHeldAsItsNodeStartsJoinsOnceItIsLetGo(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	release := holdDrive(t, b)
	adminAt := fmt.Sprintf("127.0.0.1:%d", freeBase(t, 1))
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -admin %s -device %s -device %s", p.Port, ctlGroup, freeBase(t, 3), adminAt, a, b), &out)
	up := func(n int) func() bool {
		return func() bool {
			return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == n })
		}
	}
	if !within(30*time.Second, up(1)) {
		t.Fatalf("the free drive never came up beside a held one; the node said:\n%s", out.String())
	}
	col := collector{cluster: "test", nodes: adminAt, kubectl: "/nonexistent", timeout: 3 * time.Second, config: t.TempDir()}
	said := ""
	for end := time.Now().Add(heldLong); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if failed := onCtl(t, p, func(_ *core.Context, c *meta.Control) bool {
			return c != nil && slices.Contains(c.FailedDevices(), meta.FailedDevice{Node: 2, Device: deviceID(b)})
		}); failed {
			t.Fatalf("the leader heard that a drive failed which is only held; the node said:\n%s", out.String())
		}
		said = col.collect().Text()
	}
	if !strings.Contains(said, "node-2 waits for drive "+b) {
		t.Fatalf("status does not name the held drive:\n%s", said)
	}
	release()
	if !within(30*time.Second, up(2)) {
		t.Fatalf("the drive let go of never came up; the node said:\n%s", out.String())
	}
}

// A second daemon started on the drive a running one holds never opens it, and says which drive is held.
func TestASecondDaemonNeverOpensAHeldDrive(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a := filepath.Join(dir, "dev-a")
	device(t, a, false)
	start := func(node int, out *output) string {
		at := fmt.Sprintf("127.0.0.1:%d", freeBase(t, 1))
		startNode(t, fmt.Sprintf("-node %d -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -admin %s -device %s", node, p.Port, ctlGroup, freeBase(t, 2), at, a), out)
		return at
	}
	disks := func(node uint32) int {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) int {
			if c == nil {
				return 0
			}
			return len(upDisks(c, node))
		})
	}
	var first, second output
	start(2, &first)
	if !within(30*time.Second, func() bool { return disks(2) == 1 }) {
		t.Fatalf("the first daemon's drive never came up; it said:\n%s", first.String())
	}
	at := start(3, &second)
	col := collector{cluster: "test", nodes: at, kubectl: "/nonexistent", timeout: 3 * time.Second, config: t.TempDir()}
	named := func() bool { return strings.Contains(col.collect().Text(), "node-3 waits for drive "+a) }
	if !within(30*time.Second, named) {
		t.Fatalf("the second daemon does not name the held drive; it said:\n%s", second.String())
	}
	time.Sleep(heldLong)
	if disks(3) != 0 || disks(2) != 1 || strings.Contains(second.String(), "opened log") || !named() {
		t.Fatalf("the second daemon has %d disks and the first %d, want 0 and 1; the second said:\n%s", disks(3), disks(2), second.String())
	}
}
