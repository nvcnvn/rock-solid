package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A step of a Raft shard's merge is no progress of the chunk index's: with the index's merge held
// out and a shard's merges installing, the index shows over the runs it keeps for as long as it is.
func TestAShardsMergeStepsLeaveTheIndexClockRunning(t *testing.T) {
	const minute = 60_000_000
	cfg := raftConfig()
	cfg.Log.MergeWorkers = 2
	r := newRaftRig(t, cfg, raftGeometry, 7)
	r.holdIndex = true
	k := r.shards[0]
	for i := core.InodeID(1); r.indexMerge == nil; i++ {
		if i > 10_000 {
			t.Fatal("the index's merge was never due")
		}
		r.chunkWrite(core.ChunkID{Volume: 1, Inode: i}, make([]byte, core.BlockSize))
		r.write(k, 1, 1000)
		r.settle()
	}
	r.ctx.Now, r.ctx.Raw = r.ctx.Now+minute, r.ctx.Raw+minute
	for from := r.shardSteps; r.shardSteps == from; {
		if r.ctx.Now > 2*minute {
			t.Fatal("no step of the shard's merges installed")
		}
		r.ctx.Now, r.ctx.Raw = r.ctx.Now+1_000, r.ctx.Raw+1_000
		r.write(k, 4, 4000)
		r.settle()
	}
	if most, age := r.s.IndexOver(r.ctx.Now); r.s.ix.Tree().Runs() <= most || age < minute {
		t.Fatalf("its merge held out a minute while the shard's merged, the index holds %d runs, keeps %d, shows over for %d µs",
			r.s.ix.Tree().Runs(), most, age)
	}
}
