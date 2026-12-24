package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A drive of something else, whose first block is blank, as btrfs (superblock at 64 KiB), md 1.2 (at 4 KiB) and ZFS (at 16 KiB)
// leave it, is held as the node starts. Its holder lets go of it while the node waits.
func TestZZAForeignDriveLetGoOfIsNotFormatted(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	b := filepath.Join(dir, "dev-b")
	device(t, b, false)
	f, err := os.OpenFile(b, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	magic := bytes.Repeat([]byte("_BHRfS_M"), 512)
	at := []int64{4 << 10, 64 << 10, 64 << 20, 100 << 20}
	for _, o := range at {
		if _, err := f.WriteAt(magic, o); err != nil {
			t.Fatal(err)
		}
	}
	_ = f.Close()
	release := holdDrive(t, b)
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", p.Port, ctlGroup, freeBase(t, 2), b), &out)
	time.Sleep(4 * time.Second)
	release()
	joined := within(20*time.Second, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == 1 })
	})
	got := make([]byte, len(magic))
	r, _ := os.Open(b)
	defer r.Close()
	head := make([]byte, 16)
	_, _ = r.ReadAt(head, 0)
	for _, o := range at {
		_, _ = r.ReadAt(got, o)
		t.Logf("at %d the foreign data is kept: %v", o, bytes.Equal(got, magic))
	}
	if joined || !bytes.Equal(head, make([]byte, 16)) {
		t.Errorf("the drive joined the cluster (%v), its first block now %q; the node said:\n%s", joined, head, out.String())
	}
}

// A node that waits for a held drive stops at SIGTERM, and marks nothing of it.
func TestZZANodeThatWaitsForADriveStops(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	b := filepath.Join(dir, "dev-b")
	device(t, b, false)
	holdDrive(t, b)
	var out output
	cmd := startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", p.Port, ctlGroup, freeBase(t, 2), b), &out)
	if !within(20*time.Second, func() bool { return strings.Contains(out.String(), "waiting for what holds it") }) {
		t.Fatal(out.String())
	}
	time.Sleep(time.Second)
	at := time.Now()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Logf("stopped after %v: %v\n%s", time.Since(at), err, out.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("did not stop:\n%s", out.String())
	}
}

// A drive that served, whose node restarts while it is held, is marked down meanwhile and serves again once let go.
func TestZZAServedDriveHeldAtARestart(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b")
	device(t, a, false)
	device(t, b, false)
	args := fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, freeBase(t, 3), a, b)
	up := func(n int) func() bool {
		return func() bool {
			return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == n })
		}
	}
	var o1, o2 output
	cmd := startNode(t, args, &o1)
	if !within(30*time.Second, up(2)) {
		t.Fatal(o1.String())
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	var release func()
	time.Sleep(3 * time.Second)
	release = holdDrive(t, b)
	startNode(t, args, &o2)
	at := time.Now()
	if !within(30*time.Second, up(1)) {
		t.Fatalf("the held drive is still up after 30 s: %s", o2.String())
	}
	t.Logf("one up %v after the restart", time.Since(at))
	time.Sleep(3 * time.Second)
	release()
	if !within(30*time.Second, up(2)) {
		t.Fatal(o2.String())
	}
	n := onCtl(t, p, func(_ *core.Context, c *meta.Control) int { return len(c.Disks()) })
	t.Logf("%d disks recorded; %s", n, o2.String())
}

// A mounted btrfs on a block device is named as a node's drive; its owner unmounts it while the node waits. RS_REVIEW_BLOCK=1, root.
func TestZZAMountedBtrfsIsNotFormattedOnceUnmounted(t *testing.T) {
	if os.Getenv("RS_REVIEW_BLOCK") == "" {
		t.Skip("RS_REVIEW_BLOCK not set")
	}
	run := func(name string, args ...string) string {
		t.Helper()
		b, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	dir := testDir(t)
	p := runCtl(t, dir)
	img, mnt := filepath.Join(dir, "img"), filepath.Join(dir, "mnt")
	device(t, img, false)
	_ = os.Mkdir(mnt, 0o755)
	dev := run("losetup", "--find", "--show", img)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", dev).Run() })
	run("mkfs.btrfs", "-q", "-f", dev)
	run("mount", dev, mnt)
	t.Cleanup(func() { _ = exec.Command("umount", mnt).Run() })
	data := bytes.Repeat([]byte("precious"), 32<<20/8)
	if err := os.WriteFile(filepath.Join(mnt, "f"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	var out output
	cmd := startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", p.Port, ctlGroup, freeBase(t, 2), dev), &out)
	time.Sleep(4 * time.Second)
	run("umount", mnt)
	joined := within(15*time.Second, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == 1 })
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	time.Sleep(2 * time.Second)
	b, err := exec.Command("mount", dev, mnt).CombinedOutput()
	got, _ := os.ReadFile(filepath.Join(mnt, "f"))
	if joined || err != nil || !bytes.Equal(got, data) {
		t.Errorf("the drive joined the cluster: %v; mounting it again: %v %s; its file whole: %v; the node said:\n%s", joined, err, b, bytes.Equal(got, data), out.String())
	}
}

// The same drive, free as the node starts.
func TestZZAFreeForeignDriveIsNotFormattedAtAStart(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	b := filepath.Join(dir, "dev-b")
	device(t, b, false)
	if out, err := exec.Command("mkfs.btrfs", "-q", "-f", b).CombinedOutput(); err != nil {
		t.Skipf("mkfs.btrfs: %v %s", err, out)
	}
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", p.Port, ctlGroup, freeBase(t, 2), b), &out)
	if within(15*time.Second, func() bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == 1 })
	}) {
		t.Errorf("the drive joined the cluster:\n%s", out.String())
	}
}
