package main

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node killed in the format of new drives starts again while the kernel still holds one: the pool made then, with no pg_count,
// must wait for that drive as for one under format.
func TestReviewAPoolWaitsForANewDriveThatIsHeld(t *testing.T) {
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
	code, said := admin(p, "pool", "1", "-preset", "none")
	t.Logf("pool: exit %d: %s", code, said)
	release()
	if !joined(t, p, 2, 30*time.Second) {
		t.Fatalf("the held drive never joined:\n%s", out.String())
	}
	pgs := onCtl(t, p, func(_ *core.Context, c *meta.Control) uint32 {
		for _, r := range c.Pools() {
			return r.Pool.PGCount
		}
		return 0
	})
	if want := chunkstore.PGCountFor(2, 1); code == 0 && pgs != want {
		t.Errorf("the pool was made with %d PGs, want %d for the node's 2 drives", pgs, want)
	}
}
