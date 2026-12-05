package node

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// workBlocks is a device of 256 MiB, 4,096 segments of 64 KiB, the smallest a node takes.
const workBlocks = 1 << 16

// A device written one and a half times over in 4 KiB overwrites of eight chunks, as the daemon
// runs it, keeps acknowledging every write: its cleaner copies the live blocks of its victims, and
// its index's merges keep its runs few across a checkpoint every 256 KiB of log. While its jobs are
// held, as the daemon held them before it ran any, the writes stop with the facts showing a cleaner
// pass waiting on its job, and go on once they run.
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
			r.hold = false
		}
		if !r.admitted() {
			t.Fatalf("write %d was not acknowledged: %d segments free, %d cleaner passes waiting on their job, cleaner %+v, %d index runs",
				i, st.Log().FreeSegments(), st.CleanWaiting(), st.CleanStats(), st.Index().Tree().Runs())
		}
	}
	if runs, k := st.Index().Tree().Runs(), facts(r); runs > 8 || k.IndexRuns != uint32(runs) || k.CleanerWaiting != 0 || r.hold {
		t.Errorf("the index holds %d runs, the facts %+v; the jobs held to the end: %v", runs, k, r.hold)
	}
	if cs := st.CleanStats(); cs.Copied == 0 || cs.Freed == 0 {
		t.Errorf("the cleaner %+v", cs)
	}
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
