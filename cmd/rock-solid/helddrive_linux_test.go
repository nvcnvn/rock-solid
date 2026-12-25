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

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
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

// A node killed in the format of its new drives starts again while something still holds one. The pool asked for then, with no
// pg_count, is refused, naming the drive, its node and what holds it, and once the drive joined it is sized by both.
func TestAPoolWaitsForANewDriveThatIsHeld(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	release := holdDrive(t, b)
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, freeBase(t, 3), a, b), &out)
	if !joined(t, p, 1, 30*time.Second) {
		t.Fatalf("the free drive never joined:\n%s", out.String())
	}
	want, code, said := fmt.Sprintf("node 2 waits for %s, which is open in process %d (", b, os.Getpid()), 0, ""
	named := func() bool {
		code, said = admin(p, "pool", "1", "-preset", "none")
		return code == 0 || strings.Contains(said, want)
	}
	if !within(30*time.Second, named) || code == 0 || !strings.HasPrefix(said, "rock-solid: waiting: ") {
		t.Errorf("pool: exit %d, %q, want a refusal with %q", code, said, want)
	}
	release()
	if !joined(t, p, 2, 30*time.Second) {
		t.Fatalf("the held drive never joined:\n%s", out.String())
	}
	if code, said := admin(p, "pool", "1", "-preset", "none"); code != 0 {
		t.Fatalf("with both drives joined: exit %d: %s", code, said)
	}
	pgs := onCtl(t, p, func(_ *core.Context, c *meta.Control) uint32 { return c.Pools()[0].Pool.PGCount })
	if want := chunkstore.PGCountFor(2, 1); pgs != want {
		t.Errorf("the pool has %d PGs, want %d for the node's 2 drives", pgs, want)
	}
}

// What holds a block device is found by the mount or the volume on it or on a partition of it, and nothing by those of others.
func TestTheHolderOfABlockDeviceIsItsMountOrVolume(t *testing.T) {
	sys := t.TempDir()
	write := func(name, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(sys, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sys, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("8:0/sda1/partition", "1\n")
	write("8:0/sda1/dev", "8:1\n")
	write("8:16/sdb1/partition", "1\n")
	write("8:16/sdb1/dev", "8:17\n")
	write("8:16/sdb1/holders/md0", "")
	write("8:32/holders/dm-3", "")
	write("8:48/queue/rotational", "0\n")
	const mounts = "22 1 259:1 / / rw - ext4 /dev/root rw\n36 22 8:1 / /mnt/old rw - ext4 /dev/sda1 rw\n37 22 8:64 / /srv rw - xfs /dev/sde rw\n"
	for dev, want := range map[string]string{"8:0": "which is mounted at /mnt/old", "8:16": "which is part of the volume md0", "8:32": "which is part of the volume dm-3",
		"8:48": "", "8:64": "which is mounted at /srv", "8:80": ""} {
		if got := blockHolder(sys, mounts, dev); got != want {
			t.Errorf("%s: %q, want %q", dev, got, want)
		}
	}
}

// A drive that nothing this process sees holds is still named, and no name or holder makes a node's report long.
func TestAHeldDriveIsNamedWithNoHolderFoundAndWithinItsLength(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev-a")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := holderOf(t, path); got != path+", "+heldUnseen {
		t.Errorf("%q", got)
	}
	if got := heldDrive(strings.Repeat("/long", 100), heldUnseen); len(got) != maxHolder {
		t.Errorf("%d bytes for a long path, want %d", len(got), maxHolder)
	}
}
