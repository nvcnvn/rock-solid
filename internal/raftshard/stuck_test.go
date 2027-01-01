package raftshard

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestACheckpointRewritesTheOldTailAfterASnapshotNameRound has a replica hold an uncommitted
// tail, then restore a snapshot whose data is in its runs and write the empty round that names
// the snapshot to a restart once the manifest naming those runs is durable. Its storage then
// holds the snapshot's base and hard state, and a checkpoint rewrites what it keeps at or before
// the last manifest's base: the old tail replaced by the snapshot must die, not hold the replay
// floor back for good.
func TestACheckpointRewritesTheOldTailAfterASnapshotNameRound(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	st := NewStorage()
	rs := NewRounds(3, st, 1<<20)
	var lsn uint64
	write := func(round uint64, rd *Round) []landedBlob {
		t.Helper()
		rs.Write(round, rd)
		items, err := rs.Ready(pool, nil)
		if err != nil || len(items) == 0 {
			t.Fatalf("round %d: %d blobs, %v", round, len(items), err)
		}
		out := landed(pool, items, &lsn)
		if got, err := rs.Durable(nil, refsOf(out)); err != nil || got != round {
			t.Fatalf("Durable named round %d of %d: %v", got, round, err)
		}
		return out
	}
	hs := raftpb.HardState{Term: 1, Vote: 1, Commit: 5}
	oldRd := &Round{Entries: entries(1, 10, 1, 100), HardState: hs}
	old := write(1, oldRd)
	st.Append(oldRd.Entries)
	st.SetHardState(hs)
	st.Took(1)
	base := lsn
	conf := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	snap := raftpb.SnapshotMetadata{Index: 8, Term: 2, ConfState: conf}
	hs2 := raftpb.HardState{Term: 2, Vote: 2, Commit: 8}
	write(2, &Round{Snapshot: raftpb.Snapshot{Metadata: snap}, HardState: hs2, Runs: true})
	write(3, &Round{})
	st.Took(2)
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: snap}); err != nil {
		t.Fatal(err)
	}
	st.SetHardState(hs2)
	if err := rs.Compact(snap.Index, conf); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		rs.Rewrite(base)
		if rs.HasReady() {
			break
		}
	}
	if !rs.HasReady() {
		t.Fatalf("a checkpoint's Rewrite wrote nothing for the old tail at LSN %d after the snapshot's name round, so the replay floor stays before it", old[0].ref.LSN)
	}
	for rs.HasReady() {
		items, err := rs.Ready(pool, nil)
		if err != nil || len(items) == 0 {
			t.Fatalf("rewrite Ready gave %d blobs: %v", len(items), err)
		}
		out := landed(pool, items, &lsn)
		if got, err := rs.Durable(nil, refsOf(out)); err != nil || got != 0 {
			t.Fatalf("rewrite Durable named round %d: %v", got, err)
		}
	}
	if dead := rs.Dead(nil); !slices.Contains(dead, old[0].ref) {
		t.Fatalf("after the rewrite the old tail's blob at LSN %d is not dead: dead %v", old[0].ref.LSN, dead)
	}
}

// A full shard has entries 1..4 durable with hard state commit 1, and asks for a checkpoint at
// commit 1, which compacts to 1. A later commit-only Ready applies commit 2 without a round, so
// the storage's hard state still names commit 1, as it does until the next round writes it. The
// shard must still ask for a checkpoint for the commit it applied at 2, or it stays full with no
// checkpoint due.
func TestAFullShardAsksForACheckpointForEachCommitItApplied(t *testing.T) {
	st := NewStorage()
	rs := NewRounds(3, st, 1<<20)
	st.Append(entries(1, 4, 1, 100))
	st.SetHardState(raftpb.HardState{Term: 1, Vote: 1, Commit: 1})
	rs.SetShare(100)
	if !rs.FullDue(1) {
		t.Fatal("a full shard that applied its first commit asked for no checkpoint")
	}
	if err := rs.Compact(1, raftpb.ConfState{Voters: []uint64{1}}); err != nil {
		t.Fatal(err)
	}
	if !rs.Full() {
		t.Fatalf("the shard retains %d bytes of its share 100, want it full", rs.Retained())
	}
	if !rs.FullDue(2) {
		t.Fatalf("a full shard that applied commit 2 asked for no checkpoint: its storage hard state still names commit %d", st.HardState().Commit)
	}
}
