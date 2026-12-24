package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

var bootBase = raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}

// bootReplica is a new replica's Rounds on its boot state at bootBase, landing each blob at the
// next LSN.
type bootReplica struct {
	t          *testing.T
	pool       *sim.Pool
	st         *Storage
	rs         *Rounds
	lsn, round uint64
}

func newBootReplica(t *testing.T) *bootReplica {
	st := NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: bootBase}); err != nil {
		t.Fatal(err)
	}
	return &bootReplica{t: t, pool: sim.NewPool(1<<20, 0), st: st, rs: NewBootRounds(3, st, 1<<20)}
}

func (b *bootReplica) land() {
	b.t.Helper()
	items, err := b.rs.Ready(b.pool, nil)
	if err != nil || len(items) == 0 {
		b.t.Fatalf("Ready gave %d blobs: %v", len(items), err)
	}
	var refs []disklog.BlobRef
	for _, it := range items {
		b.lsn++
		refs = append(refs, disklog.BlobRef{Segment: 1, Block: uint32(b.lsn), LSN: b.lsn})
		b.pool.Free(it.Buf)
	}
	if _, err := b.rs.Durable(nil, refs); err != nil {
		b.t.Fatal(err)
	}
}

// write writes rd as the replica's next round, and takes it into the storage once durable.
func (b *bootReplica) write(rd *Round) {
	b.t.Helper()
	b.round++
	b.rs.Write(b.round, rd)
	b.land()
	if !raft.IsEmptyHardState(rd.HardState) {
		b.st.SetHardState(rd.HardState)
	}
	b.st.Append(rd.Entries)
	b.st.Took(b.round)
}

// TestANewReplicasBootRoundsLiveUntilRunsHoldItsBase has a new replica on its boot state write its
// boot and name rounds, then only hard states, as one that votes in elections no leader of its
// group wins, so it applies nothing past its base. Its boot rounds, the only record of the base,
// stay live through those rounds; once a checkpoint's runs marked at the base are durable
// (Compact at the base) and it writes again what it keeps (Rewrite), they die.
func TestANewReplicasBootRoundsLiveUntilRunsHoldItsBase(t *testing.T) {
	b := newBootReplica(t)
	b.write(&Round{Snapshot: raftpb.Snapshot{Metadata: bootBase}})
	b.write(&Round{Snapshot: raftpb.Snapshot{Metadata: bootBase}})
	boot := b.lsn
	for term := uint64(2); term < 6; term++ {
		b.write(&Round{HardState: raftpb.HardState{Term: term, Vote: 1, Commit: 1}})
	}
	if floor := b.rs.hd.refs[0].LSN; floor > boot {
		t.Fatalf("with no run holding the base, the replica's oldest live blob is at LSN %d, past its boot rounds (to %d)", floor, boot)
	}
	if err := b.rs.Compact(bootBase.Index, bootBase.ConfState); err != nil {
		t.Fatal(err)
	}
	b.rs.Rewrite(b.lsn)
	for b.rs.HasReady() {
		b.land()
	}
	if floor := b.rs.hd.refs[0].LSN; floor <= boot {
		t.Fatalf("with runs holding the base, the replica still needs the blob at LSN %d, of its boot rounds (to %d)", floor, boot)
	}
	if got := b.st.Base(); got.Index != bootBase.Index {
		t.Fatalf("the storage's base moved to %d", got.Index)
	}
}

// TestACompactionToZeroLeavesTheCompactionWhereItWas has a replica compact its entries, then
// take Compact(0), as a step checkpoint or a restored snapshot's flush asks: a later hard state
// still frees the round that held the one before.
func TestACompactionToZeroLeavesTheCompactionWhereItWas(t *testing.T) {
	b := newBootReplica(t)
	b.write(&Round{Snapshot: raftpb.Snapshot{Metadata: bootBase}})
	b.write(&Round{HardState: raftpb.HardState{Term: 2, Vote: 1, Commit: 3}, Entries: []raftpb.Entry{{Index: 2, Term: 2}, {Index: 3, Term: 2}}})
	if err := b.rs.Compact(3, bootBase.ConfState); err != nil {
		t.Fatal(err)
	}
	if err := b.rs.Compact(0, raftpb.ConfState{}); err != nil {
		t.Fatal(err)
	}
	hs := b.lsn
	b.write(&Round{HardState: raftpb.HardState{Term: 3, Vote: 1, Commit: 3}})
	if floor := b.rs.hd.refs[0].LSN; floor <= hs {
		t.Fatalf("after a newer hard state the replica still needs the blob at LSN %d, of the round with the one before (to %d)", floor, hs)
	}
}

// TestAReplicaWithNoBlobLeftHoldsNoReplayFloor has a checkpoint kill the boot rounds of a new replica that
// wrote nothing else, as its group has no leader. ReplayLSN then follows the bases the disk's owner mails
// (Rewrite), or the log could never pass those rounds; a round written later lands past what it told.
func TestAReplicaWithNoBlobLeftHoldsNoReplayFloor(t *testing.T) {
	b := newBootReplica(t)
	b.write(&Round{Snapshot: raftpb.Snapshot{Metadata: bootBase}})
	if lsn, ok := b.rs.ReplayLSN(); !ok || lsn != 0 {
		t.Fatalf("replay LSN %d, %v with the boot round at LSN 1, want 0", lsn, ok)
	}
	if err := b.rs.Compact(bootBase.Index, bootBase.ConfState); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		b.lsn += 50
		b.rs.Rewrite(b.lsn)
		if b.rs.HasReady() {
			t.Fatal("a replica with no blob left writes something again")
		}
		if lsn, ok := b.rs.ReplayLSN(); !ok || lsn != b.lsn {
			t.Fatalf("replay LSN %d, %v with no blob left, want the base %d", lsn, ok, b.lsn)
		}
	}
	b.rs.Write(9, &Round{HardState: raftpb.HardState{Term: 2, Vote: 1, Commit: 1}})
	b.rs.Rewrite(b.lsn + 50)
	if lsn, ok := b.rs.ReplayLSN(); ok {
		t.Fatalf("replay LSN %d told with a round about to land", lsn)
	}
	told := b.lsn
	b.land()
	if lsn, _ := b.rs.ReplayLSN(); b.rs.hd.refs[0].LSN <= told || lsn >= b.rs.hd.refs[0].LSN {
		t.Fatalf("the round at LSN %d is not past the replay LSNs told, %d and %d", b.rs.hd.refs[0].LSN, told, lsn)
	}
}
