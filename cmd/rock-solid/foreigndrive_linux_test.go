package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// sumOf is the checksum of all that the file or drive at path holds.
func sumOf(t *testing.T, path string) [32]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return [32]byte(h.Sum(nil))
}

// writeAt writes data into the file at path, at byte at.
func writeAt(t *testing.T, path string, data []byte, at int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, at); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// nodeOf starts node 2 of p's cluster on the drives, saying what it prints into out.
func nodeOf(t *testing.T, p *ctl, out *output, drives ...string) *exec.Cmd {
	t.Helper()
	return startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", p.Port, ctlGroup, freeBase(t, len(drives)+1), strings.Join(drives, " -device ")), out)
}

// joined reports whether n drives of node 2 are up within d.
func joined(t *testing.T, p *ctl, n int, d time.Duration) bool {
	t.Helper()
	return within(d, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == n })
	})
}

// Issue #544: a drive with a blank first block and something else after it is refused, whole, by a node that has it to itself; its log
// names the drive, the place of the first byte that is not zero, and what clears it. Cleared that way, it joins at the next
// start, while what lies past its first 64 MiB may stay. A sparse file, which no one wrote, joins as it is.
func TestANodeLeavesADriveOfSomethingElseWhole(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	p := runCtl(t, dir)
	b, sparse := filepath.Join(dir, "dev-foreign"), filepath.Join(dir, "dev-sparse")
	device(t, b, false)
	t.Cleanup(func() { _ = os.Remove(sparse) })
	if err := os.WriteFile(sparse, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, 1<<30); err != nil {
		t.Fatal(err)
	}
	magic := bytes.Repeat([]byte("_BHRfS_M"), 512)
	for _, at := range []int64{64 << 10, 64 << 20, 100 << 20} {
		writeAt(t, b, magic, at)
	}
	before := sumOf(t, b)
	var out output
	cmd := nodeOf(t, p, &out, b, sparse)
	said := func() bool {
		s := out.String()
		return strings.Contains(s, b+", failed") && strings.Contains(s, "byte 65536 is not zero") && strings.Contains(s, "zero its first 64 MiB")
	}
	if !within(30*time.Second, said) || !joined(t, p, 1, 30*time.Second) {
		t.Fatalf("the node neither refused the one drive by name nor took the other:\n%s", out.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if sumOf(t, b) != before {
		t.Fatal("the refused drive was written")
	}
	writeAt(t, b, make([]byte, 64<<20), 0)
	var again output
	nodeOf(t, p, &again, b, sparse)
	if !joined(t, p, 2, 30*time.Second) {
		t.Fatalf("the drive did not join once cleared:\n%s", again.String())
	}
}

// sh runs a command, which the test needs to succeed.
func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	b, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, b)
	}
	return strings.TrimSpace(string(b))
}

// loopDrive is a loop device of 1 GiB, over a file of dir, for a test that has root and the tools named.
func loopDrive(t *testing.T, dir string, tools ...string) string {
	t.Helper()
	if unix.Geteuid() != 0 {
		t.Skip("needs root")
	}
	for _, tool := range append(tools, "losetup") {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	img := filepath.Join(dir, "img")
	device(t, img, false)
	b, err := exec.Command("losetup", "--find", "--show", img).CombinedOutput()
	if err != nil {
		t.Skipf("losetup: %v: %s", err, b)
	}
	dev := strings.TrimSpace(string(b))
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev).Run() })
	return dev
}

// A real btrfs, not mounted, on a block device that a node is given.
func TestANodeLeavesABtrfsDriveWhole(t *testing.T) {
	dir := testDir(t)
	dev := loopDrive(t, dir, "mkfs.btrfs")
	sh(t, "mkfs.btrfs", "-q", "-f", dev)
	before := sumOf(t, dev)
	p := runCtl(t, dir)
	var out output
	cmd := nodeOf(t, p, &out, dev)
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "is not zero") }) {
		t.Errorf("the node did not refuse the drive:\n%s", out.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if sumOf(t, dev) != before {
		t.Errorf("the btrfs was written over; the node said:\n%s", out.String())
	}
}

// A drive of something else is held as its node starts, and let go of while the node waits for it: the node takes it, finds what it
// holds, and leaves it whole.
func TestADriveOfSomethingElseLetGoOfWhileANodeWaitsStaysWhole(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	b := filepath.Join(dir, "dev-foreign")
	device(t, b, false)
	magic := bytes.Repeat([]byte("_BHRfS_M"), 512)
	for _, at := range []int64{4 << 10, 64 << 10, 64 << 20, 100 << 20} {
		writeAt(t, b, magic, at)
	}
	before := sumOf(t, b)
	release := holdDrive(t, b)
	var out output
	cmd := nodeOf(t, p, &out, b)
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "waiting for what holds it") }) {
		t.Fatalf("the node does not wait for the drive:\n%s", out.String())
	}
	release()
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "byte 4096 is not zero") }) {
		t.Errorf("the node did not refuse the drive once let go of:\n%s", out.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if sumOf(t, b) != before {
		t.Errorf("the drive was written; the node said:\n%s", out.String())
	}
}

// A node is given a drive with a mounted btrfs, whose owner unmounts it while the node waits: the file system mounts again
// with its file whole.
func TestAMountedBtrfsUnmountedWhileANodeWaitsStaysWhole(t *testing.T) {
	dir := testDir(t)
	dev, mnt := loopDrive(t, dir, "mkfs.btrfs"), filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, "mkfs.btrfs", "-q", "-f", dev)
	if b, err := exec.Command("mount", "-t", "btrfs", dev, mnt).CombinedOutput(); err != nil {
		t.Skipf("no btrfs here: %v: %s", err, b)
	}
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })
	data := bytes.Repeat([]byte("precious"), 32<<20/8)
	if err := os.WriteFile(filepath.Join(mnt, "f"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	p := runCtl(t, dir)
	var out output
	cmd := nodeOf(t, p, &out, dev)
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "waiting for what holds it") }) {
		t.Fatalf("the node does not wait for the drive:\n%s", out.String())
	}
	sh(t, "umount", mnt)
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "is not zero") }) {
		t.Errorf("the node did not refuse the drive once unmounted:\n%s", out.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !within(30*time.Second, func() bool { return exec.Command("mount", "-t", "btrfs", dev, mnt).Run() == nil }) {
		t.Fatalf("the btrfs does not mount again; the node said:\n%s", out.String())
	}
	if got, err := os.ReadFile(filepath.Join(mnt, "f")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("the file of the btrfs: %v, whole: %v", err, bytes.Equal(got, data))
	}
}

// A node that waits for a held drive stops when told to.
func TestANodeThatWaitsForADriveStopsWhenTold(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	b := filepath.Join(dir, "dev-b")
	device(t, b, false)
	holdDrive(t, b)
	var out output
	cmd := nodeOf(t, p, &out, b)
	if !within(30*time.Second, func() bool { return strings.Contains(out.String(), "waiting for what holds it") }) {
		t.Fatalf("the node does not wait for the drive:\n%s", out.String())
	}
	if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the node did not stop:\n%s", out.String())
	}
}

// A drive that served is held as its node starts again: its disk is down until the holder lets go, then up under the same ID.
func TestADriveHeldAtItsNodesRestartServesAgainOnceLetGo(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	var first, second output
	cmd := nodeOf(t, p, &first, a, b)
	if !joined(t, p, 2, 30*time.Second) {
		t.Fatalf("the drives never came up:\n%s", first.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	var release func()
	if !within(30*time.Second, func() bool {
		f, err := os.OpenFile(b, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			_ = f.Close()
			return false
		}
		release = func() { _ = f.Close() }
		return true
	}) {
		t.Fatal("the killed node's drive never became free")
	}
	t.Cleanup(func() { release() })
	nodeOf(t, p, &second, a, b)
	if !joined(t, p, 1, 60*time.Second) {
		t.Fatalf("the held drive's disk never went down:\n%s", second.String())
	}
	release()
	if !joined(t, p, 2, 30*time.Second) {
		t.Fatalf("the drive never came up again:\n%s", second.String())
	}
	if n := onCtl(t, p, func(_ *core.Context, c *meta.Control) int { return len(c.Disks()) }); n != 2 {
		t.Errorf("%d disks recorded, want the 2 the node has", n)
	}
}
