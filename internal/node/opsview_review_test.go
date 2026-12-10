package node

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// opsview review: a healthy disk taking a steady trickle of writes, one 4 KiB write a second,
// with its worker running every job at once, never shows a merge or cleaner stuck: its index
// may sit over its run limit between checkpoints, but status must not name it disk_work_stuck.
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
					t.Fatalf("write %d (%d s of one write a second): the index holds %d runs over its limit of %d for %d µs, the oldest job out is %d µs old",
						i, i+1, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs, k.OldestJobUs)
				}
			}
			t.Logf("longest over the run limit %d µs, oldest job %d µs", maxOver, maxJob)
		})
	}
}

// opsview review: an idle disk whose small index holds two or three runs, which the tree does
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
		t.Fatalf("idle with no merge due (%v) and no job out (%d µs), the index holds %d runs over its limit of %d for %d µs",
			r.d.st.MergeDue() != nil, k.OldestJobUs, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs)
	}
}
