package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestANewReplicasBootRoundsLiveUntilRunsHoldItsBase has a new replica on its boot state write its
// boot and name rounds, then only hard states, as one that votes in elections no leader of its
// group wins, so it applies nothing past its base. Its boot rounds, the only record of the base,
// stay live through those rounds; once a checkpoint's runs marked at the base are durable
// (Compact at the base) and it writes again what it keeps (Rewrite), they die.
func TestANewReplicasBootRoundsLiveUntilRunsHoldItsBase(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	base := raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}
	st := NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: base}); err != nil {
		t.Fatal(err)
	}
	rs := NewBootRounds(3, st, 1<<20)
	var lsn uint64
	land := func() {
		items, err := rs.Ready(pool, nil)
		if err != nil || len(items) == 0 {
			t.Fatalf("Ready gave %d blobs: %v", len(items), err)
		}
		var refs []disklog.BlobRef
		for _, it := range items {
			lsn++
			refs = append(refs, disklog.BlobRef{Segment: 1, Block: uint32(lsn), LSN: lsn})
			pool.Free(it.Buf)
		}
		if _, err := rs.Durable(nil, refs); err != nil {
			t.Fatal(err)
		}
	}
	round := uint64(0)
	write := func(rd *Round) {
		round++
		rs.Write(round, rd)
		land()
		if !raft.IsEmptyHardState(rd.HardState) {
			st.SetHardState(rd.HardState)
		}
		st.Took(round)
	}
	write(&Round{Snapshot: raftpb.Snapshot{Metadata: base}})
	write(&Round{Snapshot: raftpb.Snapshot{Metadata: base}})
	boot := lsn
	for term := uint64(2); term < 6; term++ {
		write(&Round{HardState: raftpb.HardState{Term: term, Vote: 1, Commit: 1}})
	}
	if floor := rs.hd.refs[0].LSN; floor > boot {
		t.Fatalf("with no run holding the base, the replica's oldest live blob is at LSN %d, past its boot rounds (to %d)", floor, boot)
	}
	if err := rs.Compact(base.Index, base.ConfState); err != nil {
		t.Fatal(err)
	}
	rs.Rewrite(lsn)
	for rs.HasReady() {
		land()
	}
	if floor := rs.hd.refs[0].LSN; floor <= boot {
		t.Fatalf("with runs holding the base, the replica still needs the blob at LSN %d, of its boot rounds (to %d)", floor, boot)
	}
	if got := st.Base(); got.Index != base.Index {
		t.Fatalf("the storage's base moved to %d", got.Index)
	}
}
