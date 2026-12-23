package looptest

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
)

// fullDiskBytes cuts the disk into segments of four blocks, so that nearly every piece needs one.
const fullDiskBytes = 16 << 20

// fullDisk fills a crash run's disk for left steps at a time, mostly once a shard's flush has a run
// written whole, by its root's piece, and goes on, so that due checkpoints fail for want of room. Its
// choices come from rnd, a source of its own. It counts the shards' flushes that failed, and those
// that had written a run whole before.
type fullDisk struct {
	rnd          *core.Rand
	left         uint64
	plant        bool
	failed, kept int
	roots        map[uint32]bool
}

func (d *fullDisk) step(c *metaCrash) {
	if d == nil {
		return
	}
	if d.plant {
		c.nm.m.d.Store().PlantGuessDead()
	}
	if d.left > 0 {
		if d.left--; d.left == 0 {
			c.nm.m.d.Store().Log().SetNoRoom(false)
		}
		return
	}
	odds := uint64(400)
	for owner, root := range d.roots {
		if f := c.flushes[owner]; root && f != nil && f.phase == 1 {
			odds = 4
		}
	}
	if d.rnd.Below(odds) == 0 {
		d.left = 1 + d.rnd.Below(60)
		c.nm.m.d.Store().Log().SetNoRoom(true)
	}
}

// end gives the disk its room back, as a settle on a full disk may never end.
func (d *fullDisk) end(c *metaCrash) {
	if d != nil && d.left > 0 {
		d.left = 0
		c.nm.m.d.Store().Log().SetNoRoom(false)
	}
}

// replied takes a shard's reply for a checkpoint, running whether the one before it neither ended
// nor failed as far as the shard's replies told.
func (d *fullDisk) replied(r *loop.Reply, running bool) {
	if d == nil {
		return
	}
	if r.Kind == loop.ReplyRuns {
		if running {
			d.failed++
			if d.roots[r.Owner] {
				d.kept++
			}
		}
		d.roots[r.Owner] = false
	}
	if len(r.Data) > 0 && r.Root {
		d.roots[r.Owner] = true
	}
}

func TestTmpFull(t *testing.T) {
	for _, cs := range strings.Split(os.Getenv("FF"), ";") {
		var seed uint64
		plant := 0
		fmt.Sscan(cs, &seed, &plant)
		t.Run("", func(t *testing.T) {
			defer func() {
				if e := recover(); e != nil {
					t.Error(cs, "PANIC", e)
				}
			}()
			t0 := time.Now()
			d := &fullDisk{plant: plant == 1, rnd: core.NewRand(seed + 1<<32), roots: map[uint32]bool{}}
			c := newMetaCrashRunOn(t, seed, 200, fullDiskBytes, d)
			t.Logf("%s: failed %d kept %d; %+v %v", cs, d.failed, d.kept, c.c, time.Since(t0))
		})
	}
}
