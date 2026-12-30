package node

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// workBlocks is a device of 256 MiB, 4,096 segments of 64 KiB, the smallest a node takes.
const workBlocks = 1 << 16

// A device written one and a half times over in 4 KiB overwrites of eight chunks, as the daemon
// runs it, keeps acknowledging every write: its cleaner copies the live blocks of its victims, and
// its index's merges keep its runs few across a checkpoint every 256 KiB of log. While its jobs are
// held, as the daemon held them before it ran any, the writes stop with the facts showing a cleaner
// pass waiting on its job and, past ops.StuckLog, the log stalled that long, and go on once they run.
func TestADeviceKeepsWritingPastItsFreeSegments(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(workBlocks))
	r.blocks = workBlocks
	r.tune = func(c *chunkstore.Config) { c.Log.MaxReplayBytes, c.Log.CompactionStepBytes = 256<<10, 256<<10 }
	writing(r)
	st := r.d.Store()
	rng := rand.New(rand.NewPCG(1, 2))
	var inodes []core.InodeID
	for i := core.InodeID(7); len(inodes) < 8; i++ {
		if core.PGIndexOf(core.ChunkID{Volume: 1, Inode: i}.Hash(), 2) == 0 {
			inodes = append(inodes, i)
		}
	}
	r.hold = true
	released := false
	for i := range workBlocks * 3 / 2 {
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+100, r.ctx.Raw+100
		inode, off := inodes[rng.IntN(len(inodes))], uint32(rng.IntN(core.BlocksPerChunk))*core.BlockSize
		if r.writeAt(uint64(i)+1, inode, off, core.BlockSize) {
			continue
		}
		if r.hold {
			if k := facts(r); k.CleanerWaiting == 0 {
				t.Fatalf("write %d was held with no cleaner pass waiting on its job in the facts", i)
			}
			for range ops.StuckLog / 1_000_000 {
				if us := stalledAtBeat(r); us >= ops.StuckLog {
					t.Fatalf("the facts time the log's stall at %d before the bound", us)
				}
			}
			if us := stalledAtBeat(r); us < ops.StuckLog {
				t.Fatalf("past the bound the facts time the log's stall at %d: %+v", us, facts(r).Space)
			}
			r.d.stall.at--
			if us := facts(r).Space.StalledUs; us != 0 {
				t.Fatalf("with a record made durable since the last heartbeat the facts time the stall at %d", us)
			}
			r.hold, released = false, true
		}
		if !r.admitted() {
			t.Fatalf("write %d was not acknowledged: %d segments free, %d cleaner passes waiting on their job, cleaner %+v, %d index runs",
				i, st.Log().FreeSegments(), st.CleanWaiting(), st.CleanStats(), st.Index().Tree().Runs())
		}
		if released {
			if us := stalledAtBeat(r); us != 0 {
				t.Fatalf("with its jobs run and the write acknowledged, the facts time a stall at %d", us)
			}
			released = false
		}
	}
	if runs, k := st.Index().Tree().Runs(), facts(r); runs > 8 || k.IndexRuns != uint32(runs) || k.CleanerWaiting != 0 || r.hold {
		t.Errorf("the index holds %d runs, the facts %+v; the jobs held to the end: %v", runs, k, r.hold)
	}
	if cs := st.CleanStats(); cs.Copied == 0 || cs.Freed == 0 {
		t.Errorf("the cleaner %+v", cs)
	}
}

// stalledAtBeat is how long r's facts say its log has stalled, a second and a heartbeat later.
func stalledAtBeat(r *devRun) core.Tick {
	r.ctx.Now, r.ctx.Raw = r.ctx.Now+1_000_000, r.ctx.Raw+1_000_000
	r.d.Take(&r.ctx, &Output{Member: true, Disks: []meta.DiskAddr{{Disk: 5, Log: r.opened.Log, At: core.NodeID{Node: 4, Loop: 3}}, {Disk: 6, Log: 66, At: core.NodeID{Node: 9, Loop: 1}}}}, &r.out)
	r.take()
	r.settle()
	return facts(r).Space.StalledUs
}

// admitted lets a second pass, then a second more, until the store admits the write it held, and
// reports whether it acknowledged it.
func (r *devRun) admitted() bool {
	for range 60 {
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+1_000_000, r.ctx.Raw+1_000_000
		r.onEvent(&core.Event{Kind: core.EvTimer, Timer: chunkstore.AdmitTimer})
		r.take()
		r.settle()
		rps := r.replies()
		r.sent = r.sent[:0]
		if len(rps) != 0 {
			return len(rps) == 1 && rps[0].Status == chunkstore.StatusOK
		}
	}
	return false
}

// facts is the device's disk as its facts show it.
func facts(r *devRun) ops.Disk {
	var f ops.Facts
	r.d.Facts(&r.ctx, &f)
	return f.Disks[0]
}

// A job held out past ops.StuckWork shows in the facts as that old, and none once it is installed;
// with its merges held, the index past its run limit shows how long it has been over.
func TestHeldJobsAndAnIndexOverItsLimitShowInTheFacts(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(workBlocks))
	r.blocks = workBlocks
	r.tune = func(c *chunkstore.Config) { c.Log.MaxReplayBytes, c.Log.CompactionStepBytes = 256<<10, 256<<10 }
	writing(r)
	r.hold = true
	var k ops.Disk
	for i := uint64(1); len(r.jobs) == 0 || k.IndexOverUs == 0; i++ {
		if i > workBlocks {
			t.Fatalf("no job out or index over its limit after %d writes: %+v", i, k)
		}
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+100, r.ctx.Raw+100
		r.writeAt(i, 7, uint32(i%core.BlocksPerChunk)*core.BlockSize, core.BlockSize)
		k = facts(r)
	}
	if k.IndexRuns <= k.IndexRunLimit {
		t.Fatalf("the index over its limit holds %d runs against %d", k.IndexRuns, k.IndexRunLimit)
	}
	r.ctx.Now, r.ctx.Raw = r.ctx.Now+ops.StuckWork, r.ctx.Raw+ops.StuckWork
	if k = facts(r); k.OldestJobUs < ops.StuckWork || k.IndexOverUs < ops.StuckWork {
		t.Fatalf("held past the bound, the facts give the oldest job out %d µs, the index over its limit %d µs", k.OldestJobUs, k.IndexOverUs)
	}
	r.hold = false
	r.settle()
	if k = facts(r); k.OldestJobUs != 0 || len(r.jobs) != 0 || k.IndexOverUs != 0 {
		t.Fatalf("with every job installed the oldest job out is %d µs old, %d left, the index %d runs over the %d it keeps for %d µs",
			k.OldestJobUs, len(r.jobs), k.IndexRuns, k.IndexRunLimit, k.IndexOverUs)
	}
}

// A log's stall is timed from the first heartbeat that finds items waiting for room, over those that find the same with nothing made
// durable since, and anew once a record became durable or no item waits.
func TestALogsStallIsTimedWhileNothingIsWritten(t *testing.T) {
	var s stall
	for _, c := range []struct {
		now     core.Tick
		stalled bool
		durable uint64
		since   core.Tick
	}{{10, false, 5, 0}, {20, true, 5, 20}, {30, true, 5, 20}, {40, true, 6, 40}, {50, true, 6, 40}, {60, false, 6, 0}, {70, true, 6, 70}} {
		if s.note(c.now, c.stalled, c.durable); s.since != c.since {
			t.Fatalf("at %d the stall is timed from %d, not %d", c.now, s.since, c.since)
		}
	}
	r := newDevRun(t, sim.NewDisk(workBlocks))
	r.blocks = workBlocks
	writing(r)
	r.d.stall = stall{since: 1, at: r.d.st.Log().DurableLSN()}
	r.ctx.Now += ops.StuckWork
	if k := facts(r); k.Space.StalledUs != 0 {
		t.Fatalf("a log no item waits in gives %+v", k.Space)
	}
	r.d.Take(&r.ctx, &Output{Member: true}, &r.out)
	if r.d.stall != (stall{}) {
		t.Fatalf("a heartbeat that finds no item waiting leaves %+v", r.d.stall)
	}
}

// A merge that keeps installing steps is no stuck merge, however long the index stays over the
// runs it keeps: a running merge's inputs count until its last step. With its merge held until the
// index is over, then a step installed every half of ops.StuckWork, the facts count the time over
// from the last step, never from when the index went over.
func TestAMergeInstallingStepsKeepsTheIndexClockDown(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(workBlocks))
	r.blocks = workBlocks
	r.tune = func(c *chunkstore.Config) {
		c.Log.MaxReplayBytes, c.Log.CompactionStepBytes, c.Log.MaxRecordBytes = 1<<20, core.BlockSize, 16<<10
	}
	writing(r)
	r.hold = true
	var k ops.Disk
	inode := core.InodeID(7)
	for i := uint64(1); len(r.jobs) == 0 || k.IndexOverUs == 0; i++ {
		if i > workBlocks {
			t.Fatalf("no job out or index over its limit after %d writes: %+v", i, k)
		}
		for inode++; core.PGIndexOf(core.ChunkID{Volume: 1, Inode: inode}.Hash(), 2) != 0; inode++ {
		}
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+100, r.ctx.Raw+100
		r.writeAt(i, inode, 0, core.BlockSize)
		k = facts(r)
	}
	over := 0
	for len(r.jobs) > 0 && k.IndexRuns > k.IndexRunLimit {
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+ops.StuckWork/2, r.ctx.Raw+ops.StuckWork/2
		j := r.jobs[0]
		r.jobs = r.jobs[1:]
		j.Run(r.ctx.Pool)
		r.out.Reset()
		r.d.Install(&r.ctx, j.Job, &r.out)
		r.take()
		r.settle()
		if k = facts(r); k.IndexRuns > k.IndexRunLimit {
			over++
			if k.IndexOverUs >= ops.StuckWork/2 {
				t.Fatalf("step %d installed just now, the index %d runs over %d shows over for %d µs", over, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs)
			}
		}
	}
	if over < 2 {
		t.Fatalf("the index stayed over across %d installed steps, too few to tell", over)
	}
}

// A healthy disk taking a steady trickle of writes, one 4 KiB write a second, with its worker
// running every job at once, never shows a merge or cleaner stuck: its index may hold a run or two
// more than its run limit, below the four that start a merge, but no more than it keeps.
func TestASlowSteadyWriterNeverLooksStuck(t *testing.T) {
	for _, c := range []struct {
		name string
		tune func(*chunkstore.Config)
	}{
		{"default", nil},
		{"small steps", func(c *chunkstore.Config) { c.Log.MaxReplayBytes, c.Log.CompactionStepBytes = 256<<10, 256<<10 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDevRun(t, sim.NewDisk(workBlocks))
			r.blocks = workBlocks
			r.tune = c.tune
			writing(r)
			rng := rand.New(rand.NewPCG(1, 2))
			var inodes []core.InodeID
			for i := core.InodeID(7); len(inodes) < 64; i++ {
				if core.PGIndexOf(core.ChunkID{Volume: 1, Inode: i}.Hash(), 2) == 0 {
					inodes = append(inodes, i)
				}
			}
			var maxOver, maxJob core.Tick
			for i := range uint64(4 * 3600) {
				r.ctx.Now, r.ctx.Raw = r.ctx.Now+1_000_000, r.ctx.Raw+1_000_000
				inode, off := inodes[rng.IntN(len(inodes))], uint32(rng.IntN(core.BlocksPerChunk))*core.BlockSize
				if !r.writeAt(i+1, inode, off, core.BlockSize) && !r.admitted() {
					t.Fatalf("write %d was not acknowledged", i)
				}
				k := facts(r)
				maxOver, maxJob = max(maxOver, k.IndexOverUs), max(maxJob, k.OldestJobUs)
				if k.IndexOverUs >= ops.StuckWork || k.OldestJobUs >= ops.StuckWork {
					t.Fatalf("write %d (%d s of one write a second): the index holds %d runs over the %d it keeps for %d µs, the oldest job out is %d µs old",
						i, i+1, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs, k.OldestJobUs)
				}
			}
			t.Logf("longest over the run limit %d µs, oldest job %d µs", maxOver, maxJob)
		})
	}
}

// An idle disk whose small index holds two or three runs, which the tree does
// not merge below its trigger of four runs whatever its run limit, has no merge stuck: no merge
// is due. Its facts must not show its index over its limit for ever, or status names a healthy
// idle disk disk_work_stuck.
func TestAnIdleDiskWithAFewRunsDoesNotLookStuck(t *testing.T) {
	r := newDevRun(t, sim.NewDisk(workBlocks))
	r.blocks = workBlocks
	r.tune = func(c *chunkstore.Config) { c.Log.MaxReplayBytes = 256 << 10 }
	writing(r)
	for i := uint64(1); r.d.st.Index().Tree().Runs() < 2; i++ {
		if i > workBlocks {
			t.Fatal("the index never held two runs")
		}
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+1_000, r.ctx.Raw+1_000
		if !r.writeAt(i, 7, uint32(i%core.BlocksPerChunk)*core.BlockSize, core.BlockSize) {
			t.Fatalf("write %d was not acknowledged", i)
		}
	}
	r.ctx.Now, r.ctx.Raw = r.ctx.Now+2*ops.StuckWork, r.ctx.Raw+2*ops.StuckWork
	r.settle()
	if k := facts(r); k.IndexOverUs >= ops.StuckWork {
		t.Fatalf("idle with no merge due (%v) and no job out (%d µs), the index holds %d runs over the %d it keeps for %d µs",
			r.d.st.MergeDue() != nil, k.OldestJobUs, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs)
	}
}
