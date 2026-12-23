package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A drive with data that shows no blocks while its node starts, and all of them a moment later, stays failed until the
// node's next start, says why to the operator, and comes back then with its log.
func TestReviewADriveOfNoBlocksForAMomentIsBackAtTheNextStart(t *testing.T) {
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b, away := filepath.Join(dir, "dev-a"), filepath.Join(dir, "dev-b"), filepath.Join(dir, "away")
	device(t, a, false)
	device(t, b, false)
	t.Cleanup(func() { _ = os.Remove(away) })
	base, adminPort := freeBase(t, 3), freeBase(t, 1)
	args := fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -admin 127.0.0.1:%d -device %s -device %s", p.Port, ctlGroup, base, adminPort, a, b)
	up := func(n int) bool {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(upDisks(c, 2)) == n })
	}
	total := func() int {
		return onCtl(t, p, func(_ *core.Context, c *meta.Control) int { return len(c.Disks()) })
	}
	var out output
	node := startNode(t, args, &out)
	if !within(30*time.Second, func() bool { return up(2) }) {
		t.Fatalf("two good disks never came up:\n%s", out.String())
	}
	_ = node.Process.Signal(syscall.SIGKILL)
	_ = node.Wait()

	if err := os.Rename(b, away); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out2 output
	node = startNode(t, args, &out2)
	if !within(30*time.Second, func() bool { return up(1) && strings.Contains(out2.String(), "0 bytes") }) {
		t.Fatalf("the good disk never came up alone:\n%s", out2.String())
	}
	if err := os.Rename(away, b); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if up(2) {
			t.Fatal("the drive came back with no restart: good, but the node opens a device at its start alone")
		}
	}
	_, said := admin(p, "disk", "failed", "-nodes", fmt.Sprintf("127.0.0.1:%d", adminPort))
	t.Logf("the node says:\n%s\ndisk failed says:\n%s", out2.String(), said)
	if !strings.Contains(said, "not one or more whole blocks: 0 bytes") {
		t.Errorf("disk failed does not say why")
	}
	_ = node.Process.Signal(syscall.SIGKILL)
	_ = node.Wait()

	var out3 output
	startNode(t, args, &out3)
	if !within(30*time.Second, func() bool { return up(2) }) || total() != 2 {
		t.Fatalf("after a restart the drive is not back as itself, %d disks known:\n%s", total(), out3.String())
	}
}
