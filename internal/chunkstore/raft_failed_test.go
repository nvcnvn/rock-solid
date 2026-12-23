package chunkstore

import "testing"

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
