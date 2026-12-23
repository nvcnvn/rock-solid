package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// newUnmounted is a purge run no client ever mounted: its storage nodes start no session, and volume 1 is empty.
func newUnmounted(t *testing.T) *purgeRun {
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{unmounted: true})
	if err := r.volumes(); err != nil {
		t.Fatal(err)
	}
	r.onCtl(func(_ *core.Context, c *meta.Control) {
		if n := len(c.SessionTable().Sessions); n != 0 {
			t.Errorf("%d sessions started", n)
		}
	})
	return r
}

func (r *purgeRun) recordGone() bool {
	_, a := r.leader()
	if a == nil {
		return false
	}
	_, ok := volumeRecord(a, 1)
	return !ok
}

// A volume made and deleted before any client mounts goes with its record, also when the
// control plane's leader crashes once it listed the volume.
func TestAVolumeNobodyEverMountedIsDeleted(t *testing.T) {
	for name, crash := range map[string]bool{"one leader": false, "the leader crashes": true} {
		t.Run(name, func(t *testing.T) {
			r := newUnmounted(t)
			if err := r.deleteVolume(); err != nil {
				t.Fatal(err)
			}
			if crash {
				if !r.until(settleWithin, func() bool { _, ok := r.deleting(); return ok }) {
					t.Fatalf("at %d the control plane lists no volume 1", r.s.Time())
				}
				r.s.CrashFor(uint32(r.nodesRun.leader())+firstVoter, 10*Interval)
			}
			if !r.until(purgeWithin, r.recordGone) {
				d, ok := r.deleting()
				t.Fatalf("at %d volume 1's record stays, listed %v: %+v", r.s.Time(), ok, d)
			}
			if err := r.inv.Check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The first client of a cluster mounts, writes no data and dies: its session leaves the table once
// every storage node holds its fence, or its locks would stay held.
func TestAFirstSessionThatNeverWroteIsFenced(t *testing.T) {
	r := newUnmounted(t)
	r.onCtl(func(_ *core.Context, c *meta.Control) { c.StartSession(firstStore, 1) })
	held := func() int {
		l := r.nodesRun.leader()
		if l < 0 || r.vs[l].h == nil || r.vs[l].h.Control() == nil {
			return -1
		}
		return len(r.vs[l].h.Control().SessionTable().Sessions)
	}
	if !r.until(settleWithin, func() bool { return held() == 1 }) {
		t.Fatalf("at %d the session never started", r.s.Time())
	}
	if !r.until(purgeWithin, func() bool { return held() == 0 }) {
		t.Fatalf("at %d the dead client's session is still in the table: %+v", r.s.Time(), r.vs[r.nodesRun.leader()].h.Control().SessionTable())
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}
