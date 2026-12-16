package chunkstore

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// TestAHostedShardThatOnlyFollowsMovesItsReplayLSNPastItsBootRound has a shard on its boot state
// (base 1, applied 1) write its boot round, then only hard states of rising terms, as a voter no
// leader's entries reach, through due checkpoints marked at the base: the replay LSN each names it
// with moves past its boot round, which those checkpoints' runs now hold, and a restart restores it.
func TestAHostedShardThatOnlyFollowsMovesItsReplayLSNPastItsBootRound(t *testing.T) {
	r := newRaftRig(t, raftConfig(), raftGeometry)
	k := newKVShard(t, 7, r.maxPiece)
	base := raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: kvConf}
	if err := k.st.ApplySnapshot(raftpb.Snapshot{Metadata: base}); err != nil {
		t.Fatal(err)
	}
	if err := k.tree.Put(kvKey(1), kvPayload(1, 8)); err != nil {
		t.Fatal(err)
	}
	k.applied = 1
	r.s.AddRaft(k.owner, k.st, k)
	r.shards = append(r.shards, k)
	submit := func(rd raftshard.Round) {
		t.Helper()
		k.flush++
		k.rounds[k.flush] = rd
		if err := r.s.WriteRound(&r.ctx, k.owner, k.flush, &rd, &r.out); err != nil {
			t.Fatal(err)
		}
		r.take()
		r.settle()
	}
	submit(raftshard.Round{Snapshot: raftpb.Snapshot{Metadata: base}})
	boot := r.s.log.DurableLSN()
	var replay []uint64
	for term := uint64(2); term < 8; term++ {
		submit(raftshard.Round{HardState: raftpb.HardState{Term: term, Vote: 2, Commit: 1}})
		r.s.beginCheckpoint(&r.ctx, true, &r.out)
		r.take()
		r.settle()
		replay = append(replay, r.s.shards[0].replay)
	}
	if last := replay[len(replay)-1]; last < boot {
		t.Fatalf("through due checkpoints marked at its base the shard is named with replay LSNs %v, before its boot round (durable at %d)", replay, boot)
	}
	r.crash(core.NewRand(1))
	if b := r.shards[0].st.Base(); b.Index != base.Index {
		t.Fatalf("the shard restored base %d, want %d", b.Index, base.Index)
	}
}
