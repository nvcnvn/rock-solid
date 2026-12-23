package looptest

import (
	"errors"
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// review: what the full-disk run (TestMetaReplicasOnADiskThatFillsRecover) reaches over FULL_SEEDS
// seeds. It checks nothing beyond that run.
func TestReviewWhatTheFullDiskRunReaches(t *testing.T) {
	raftshard.Review = raftshard.ReviewCounts{}
	first, seeds := envInt("FULL_FIRST", 0), envInt("FULL_SEEDS", 40)
	fulls, failed, kept, frozen, snaps, taken, snapsFull, snapFrozen, after, dropped, quiet := 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0
	for s := range seeds {
		d := &fullDisk{rnd: core.NewRand(uint64(first+s) + 1<<32), roots: map[uint32]bool{}}
		c := newMetaCrashRunOn(t, uint64(first+s), 200, fullDiskBytes, d)
		if err := c.serves(); err != nil {
			t.Fatal(err)
		}
		fulls, failed, kept = fulls+d.fulls, failed+d.failed, kept+d.kept
		taken += d.taken
		frozen, snapsFull, snapFrozen, snaps = frozen+d.frozen, snapsFull+d.snapsFull, snapFrozen+d.snapFrozen, snaps+c.c.snaps
		if d.failed == 0 {
			quiet++
		}
		for tok, err := range c.nm.answers {
			switch {
			case tok <= d.firstFail || d.failed == 0:
			case err == nil:
				after++
			case errors.Is(err, raft.ErrProposalDropped):
				dropped++
			}
		}
	}
	t.Logf("%d seeds (%d with no failed flush): the disk was full %d times; %+v", seeds, quiet, fulls, raftshard.Review)
	t.Logf("flushes failed %d, with a run written whole %d; ticks that saw a replica's memtable frozen after a failure %d", failed, kept, frozen)
	t.Logf("snapshots sent %d, seen taken %d, while the disk was full %d, taken while the learner's memtable was left frozen %d", snaps, taken, snapsFull, snapFrozen)
	t.Logf("Txns answered applied after a run's first failed flush %d, dropped %d", after, dropped)
}

// review: the seeds of FULL_SEEDS whose run fails with #450 or #470 planted, as the run is and with
// the crash aimed at the first manifest a header names after a failed checkpoint.
func TestReviewAnAimedCrashFindsWhatTheFullDiskRunMisses(t *testing.T) {
	first, seeds := envInt("FULL_FIRST", 0), envInt("FULL_SEEDS", 12)
	type kase struct {
		name                     string
		aim, markNewest, snapAny bool
		replay                   uint64
	}
	var cases []kase
	for _, replay := range []uint64{32 << 10, 256 << 10} {
		for _, aim := range []bool{false, true} {
			cases = append(cases, kase{"no bug", aim, false, false, replay}, kase{"#450", aim, true, false, replay}, kase{"#470", aim, false, true, replay})
		}
	}
	for i, k := range cases {
		if part := envInt("FULL_PART", -1); part >= 0 && i%3 != part {
			continue
		}
		caught, aimed, what := 0, 0, ""
		for s := range seeds {
			d := &fullDisk{rnd: core.NewRand(uint64(first+s) + 1<<32), roots: map[uint32]bool{}, aim: k.aim, markNewest: k.markNewest, snapAny: k.snapAny, replay: k.replay}
			func() {
				defer func() {
					aimed += d.aimed
					if e := recover(); e != nil {
						if caught++; what == "" {
							what = fmt.Sprint(e)
						}
					}
				}()
				newMetaCrashRunOn(fatalCatcher{t}, uint64(first+s), 200, fullDiskBytes, d)
			}()
		}
		t.Logf("%-7s max_replay %3d KiB, aimed %-5v: caught in %d of %d seeds, %d aimed crashes; %s", k.name, k.replay>>10, k.aim, caught, seeds, aimed, what)
	}
}

// review: TestReviewAFailedCheckpointIsBegunOnceInAPass on a node's own device (node.Device), whose
// metadata replicas are the crash run's: a pass that begins one failing checkpoint after another
// panics at the thousandth in a row at one base (Host.BeginFlush's counter), in place of a hang.
func TestReviewOverlappingWritesOnAFullDevice(t *testing.T) {
	endless, what := 0, ""
	raftshard.Review = raftshard.ReviewCounts{}
	const runs = 32
	for before := range runs {
		d := &fullDisk{rnd: core.NewRand(uint64(before)), roots: map[uint32]bool{}, replay: 64 << 10}
		c := newMetaCrashRunOn(t, uint64(before), 0, storetest.DiskBytes, d)
		write := func() {
			c.nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: crashWriteTimer, IO: 1})
		}
		for range before {
			write()
			c.nm.settle()
		}
		log := c.nm.m.d.Store().Log()
		func() {
			defer func() {
				if e := recover(); e != nil {
					endless++
					what = fmt.Sprintf("after %d writes: %v", before, e)
				}
			}()
			for range 6 {
				// The first write takes the last free segment, and the second waits for it to be durable.
				write()
				for log.InFlight() == 0 && c.step() {
				}
				log.SetNoRoom(true)
				for range 8 {
					write()
					c.propose(1, 60)
					c.step()
				}
				c.nm.settle()
				log.SetNoRoom(false)
			}
		}()
	}
	t.Logf("%d checkpoints failed", raftshard.Review.Failed)
	if endless > 0 {
		t.Errorf("%d of %d runs: %s", endless, runs, what)
	}
}
