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
