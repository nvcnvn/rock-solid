package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A drain sent the moment a restarted single voter leads again, before the nodes' next heartbeat
// carries the disks' sizes, on node 2 with three disks and node 3 with two under rep2 by disk, is
// not refused as one no disk can take.
func TestADrainRightAfterATakeoverIsNotRefusedAsOneNoDiskCanTake(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	base := freeBase(t, 10)
	p, stop := runCtlOn(t, dir, base, true)
	a, b, c3, d3, e := filepath.Join(dir, "rv-a"), filepath.Join(dir, "rv-b"), filepath.Join(dir, "rv-c"), filepath.Join(dir, "rv-d"), filepath.Join(dir, "rv-e")
	for _, path := range []string{a, b, c3, d3, e} {
		device(t, path, false)
	}
	ctlFlag := fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", base, ctlGroup)
	var out2, out3 output
	startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -peers 3=127.0.0.1:%d -device %s -device %s -device %s", ctlFlag, base+1, base+5, a, b, e), &out2)
	startNode(t, fmt.Sprintf("-node 3 %s -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -device %s -device %s", ctlFlag, base+5, base+1, c3, d3), &out3)
	disksUp(t, []*ctl{p}, map[uint32]int{2: 3, 3: 2}, func() string { return out2.String() + out3.String() })
	if code, said := admin(p, "pool", "1", "-replicas", "2", "-min-live", "2", "-failure-domain", "disk", "-pg-count", "16"); code != 0 {
		t.Fatalf("pool: %d %s", code, said)
	}
	if s, ok := moving(func() (string, bool) {
		n := onLeader(t, p, func(_ *core.Context, c *meta.Control) int {
			k := 0
			if len(c.Table().Pools) == 1 {
				for _, pg := range c.Table().Pools[0].PGs {
					if len(pg.Members) == 2 {
						k++
					}
				}
			}
			return k
		})
		return fmt.Sprint(n), n == 16
	}); !ok {
		t.Fatalf("pool never placed: %s", s)
	}
	drained := onLeader(t, p, func(_ *core.Context, c *meta.Control) uint32 { return diskOf(c, e) })

	stop()
	p = func() *ctl { q, _ := runCtlOn(t, dir, base, false); return q }()
	var unsized int
	var direct error
	end := time.Now().Add(2 * time.Minute)
	for {
		led := onCtl(t, p, func(_ *core.Context, c *meta.Control) bool {
			if c == nil {
				return false
			}
			unsized = len(slices.DeleteFunc(c.AppendDisks(nil), func(d chunkstore.Disk) bool { return d.Blocks != 0 }))
			direct = c.Drainable(drained, c.AppendDisks(nil))
			return true
		})
		if led || time.Now().After(end) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	code, said := admin(p, "disk", "drain", fmt.Sprint(drained))
	t.Logf("first lead: %d disks unsized, Drainable: %v; CLI drain right after: %d %q", unsized, direct, code, said)
	if errors.Is(direct, meta.ErrNoDestination) || strings.Contains(said, meta.ErrNoDestination.Error()) {
		t.Fatalf("a drain four disks can take was refused as one no disk can take")
	}
}
