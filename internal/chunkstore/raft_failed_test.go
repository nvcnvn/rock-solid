package chunkstore

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

// A due checkpoint that fails leaves each shard named with the replay LSN of the last that ended,
// so a step checkpoint after it pairs the runs it carries with the replay LSN they were marked at.
func TestAFailedDueCheckpointKeepsTheShardsReplayLSN(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	k := r.shards[0]
	for r.s.shards[0].replay == 0 || k.st.Base().Index == 0 {
		r.write(k, 4, 4000)
		r.settle()
	}
	old := r.s.shards[0].replay
	for range 5 {
		r.write(k, 4, 4000)
	}
	r.settle()
	durable := r.s.log.DurableLSN()
	idx, err := r.s.beginShards(&r.ctx, true, durable, nil)
	if err != nil {
		t.Fatal(err)
	}
	if idx[0].ReplayLSN == old {
		t.Fatalf("the failed due checkpoint names the shard with %d, its last's replay LSN", old)
	}
	r.s.shardFlushesFailed()
	if idx, err = r.s.beginShards(&r.ctx, false, durable, nil); err != nil {
		t.Fatal(err)
	}
	if len(idx) != 1 || idx[0].ReplayLSN != old {
		t.Fatalf("the step checkpoint after a failed due one names %v, want replay LSN %d", idx, old)
	}
}

// A due checkpoint after one that failed writes a hosted shard's memtable as the failed one froze
// it, so the shard's log compacts to that one's mark, not to what the shard applied since.
func TestADueCheckpointAfterAFailedOneCompactsAShardToWhatItWrites(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	k := r.shards[0]
	r.write(k, 4, 4000)
	r.settle()
	begin := func() uint64 {
		if _, err := r.s.beginShards(&r.ctx, true, r.s.log.DurableLSN(), nil); err != nil {
			t.Fatal(err)
		}
		return r.s.shards[0].compact
	}
	mark, applied := begin(), k.applied
	r.s.shardFlushesFailed()
	r.write(k, 4, 4000)
	for k.applied == applied && r.step() {
	}
	if again := begin(); mark == 0 || k.applied == applied || again != mark {
		t.Fatalf("the shard at %d froze its memtable at %d; the next checkpoint compacts it to %d", k.applied, mark, again)
	}
}

// unmoved is a hosted shard whose mark its tree already holds, so that a checkpoint finds no memtable
// of it to freeze.
type unmoved struct{ *kvShard }

func (u unmoved) Mark() (uint64, raftpb.ConfState) { return u.applied, kvConf }

// A due checkpoint that finds nothing of a hosted shard to freeze, as its runs hold all it applied,
// compacts the shard's log to that.
func TestADueCheckpointWithNothingToFreezeCompactsAShardToItsMark(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	k := r.shards[0]
	r.write(k, 4, 4000)
	r.settle()
	r.s.RemoteFull()
	r.chunkWrite(chunkC, []byte{1})
	r.settle()
	r.s.shards[0].sh = unmoved{k}
	for _, due := range []bool{false, true} {
		if _, err := r.s.beginShards(&r.ctx, due, r.s.log.DurableLSN(), nil); err != nil {
			t.Fatal(err)
		}
		if k.tree.Frozen() {
			t.Fatal("the shard's tree had a memtable to freeze")
		}
		if due && r.s.shards[0].compact != k.applied {
			t.Fatalf("the shard's log compacts to %d, its runs holding %d", r.s.shards[0].compact, k.applied)
		}
		r.s.shardFlushesFailed()
	}
}

// The log refuses a due checkpoint, as while one runs that the store does not know of: the store owes it
// still, since whoever asked for it does not ask again.
func TestACheckpointTheLogRefusesIsStillOwed(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, fill(4096, 1), 0))
	if err := h.s.log.BeginCheckpoint(nil); err != nil {
		t.Fatal(err)
	}
	h.s.beginCheckpoint(&h.ctx, true, &h.out)
	if h.s.checkpointing || !h.s.failed {
		t.Fatalf("after the log refused a due checkpoint: running %v, owed %v", h.s.checkpointing, h.s.failed)
	}
}
