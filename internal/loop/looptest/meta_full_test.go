package looptest

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// fullDiskBytes cuts the disk into segments of four blocks, so that nearly every piece needs one.
const fullDiskBytes = 16 << 20

// fullDisk fills a crash run's disk for left steps at a time, mostly once a shard's flush has a run
// written whole, by its root's piece, and goes on, so that due checkpoints fail for want of room; the
// disk has room while the run settles, restarts and checks. Its choices come from rnd, a source of
// its own. It counts the shards' flushes that failed, and those that had written a run whole before.
// With plant the store takes every piece of a failed flush as dead.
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
		c.nm.m.d.Store().RaftHost().PlantGuessDead()
	}
	d.holds(c)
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

// holds fails the run if a replica's tree keeps a piece in a segment the log counts none in, and so
// may write over.
func (d *fullDisk) holds(c *metaCrash) {
	log := c.nm.m.d.Store().Log()
	for _, g := range append(c.hosted(), crashGroup) {
		for _, a := range c.replicas(g) {
			for _, ref := range a.Shard().State().Tree().Pieces(nil) {
				if !log.HoldsPiece(ref.Segment) {
					c.t.Fatalf("the log counts no piece in segment %d, though replica %d of group %d keeps %v", ref.Segment, a.ReplicaID(), g, ref)
				}
			}
		}
	}
}

// end gives the disk its room back, as a settle on a full disk may never end.
func (d *fullDisk) end(c *metaCrash) {
	if d != nil && d.left > 0 {
		d.left = 0
		c.nm.m.d.Store().Log().SetNoRoom(false)
	}
}

// goesOn gives the settled run a Txn for each voter on the device and a few chunk writes, and fails it
// unless a checkpoint ends, as the disk has room. A store that stopped, as one does whose naming round
// under a removed shard's owner failed for room, waits for its restart.
func (d *fullDisk) goesOn(c *metaCrash) {
	if d == nil || !c.nm.m.d.Store().Serving() {
		return
	}
	for _, g := range c.hosted() {
		c.post(g, 1, 100)
	}
	log := c.nm.m.d.Store().Log()
	for manifest, n := log.Manifest().LSN, 0; log.Manifest().LSN == manifest; n++ {
		if n == 6 {
			c.t.Fatalf("no checkpoint ended in %d writes with %d segments free", n, log.FreeSegments())
		}
		c.nm.m.d.Store().RemoteFull()
		c.nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: crashWriteTimer, IO: 1})
		c.nm.settle()
		c.observe()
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

// metaFullRun is newMetaCrashRunOn's run on a small disk that fullDisk fills, planted or not.
func metaFullRun(t testing.TB, seed uint64, plant bool) (*metaCrash, *fullDisk) {
	d := &fullDisk{plant: plant, rnd: core.NewRand(seed + 1<<32), roots: map[uint32]bool{}}
	c := newMetaCrashRunOn(t, seed, 200, fullDiskBytes, d)
	if err := c.serves(); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	return c, d
}

// [property] The replicas of TestMetaReplicasOnADeviceCheckpointCompactAndRecover on a disk that
// runs out of room now and then, so that checkpoints fail at every point of a replica's flush, keep
// all that run checks: the disk opens after each crash, every replica restarts with what it
// answered, and each group serves at the end; and a checkpoint ends once a settled disk has room.
func TestMetaReplicasOnADiskThatFillsRecover(t *testing.T) {
	var failed, kept int
	seeds.Run(t, 0, 4, func(seed uint64) {
		_, d := metaFullRun(t, seed, false)
		failed, kept = failed+d.failed, kept+d.kept
	})
	t.Logf("%d flushes failed, %d of them with a run written whole", failed, kept)
	if seeds.Default() && (failed < 80 || kept < 20) {
		t.Fatalf("over the seeds %d flushes failed and %d of them had written a run whole, below 80 and 20", failed, kept)
	}
}

// fatalCatcher records a Fatal instead of ending the test, unwinding.
type fatalCatcher struct{ testing.TB }

func (c fatalCatcher) Fatal(args ...any)                 { panic(fmt.Sprint(args...)) }
func (c fatalCatcher) Fatalf(format string, args ...any) { panic(fmt.Sprintf(format, args...)) }

// A store that takes every piece of a failed flush as dead, those of the runs the replica's tree
// keeps too, writes over them and fails the run.
func TestTakingAFailedFlushsRunsAsDeadFailsTheFullDiskRun(t *testing.T) {
	if !seeds.Catch(t, &seeds.Budget{Seeds: 44}, 6, seeds.For(6, 40), func(seed uint64) (caught bool, _ error) {
		defer func() {
			if e := recover(); e != nil {
				t.Log(e)
				caught = true
			}
		}()
		metaFullRun(fatalCatcher{t}, seed, true)
		return false, nil
	}) {
		t.Fatal("no seed's run failed with the bug planted")
	}
}
