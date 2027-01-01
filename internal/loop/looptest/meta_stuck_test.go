package looptest

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// tail sends the follower n entries of size bytes, each a Txn putting one key, its leader has not committed.
func (f *metaFollower) tail(n, size int) {
	data := append([]byte{1, 0, 1, byte(meta.OpPut), 2, 1, 't', byte(size - 8)}, make([]byte, size-8)...)
	for range n {
		f.send(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: min(f.last, 2), Index: f.last, Commit: 1,
			Entries: []raftpb.Entry{{Term: 2, Index: f.last + 1, Data: data}}})
		f.last++
	}
}

// restoreOverTail has the follower hold a tail no majority took, and the leader of the next term send
// it a snapshot whose index lies inside the tail, which it replaces.
func (f *metaFollower) restoreOverTail() {
	f.tail(10, 100)
	f.last -= 3
	f.acked = 0
	f.send(raftpb.Message{Type: raftpb.MsgSnap, From: 2, Term: 3, Snapshot: &raftpb.Snapshot{Data: []byte{1},
		Metadata: raftpb.SnapshotMetadata{Index: f.last, Term: 3, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}})
	if f.acked != f.last {
		f.t.Fatalf("the follower acknowledged %d, its snapshot's index is %d", f.acked, f.last)
	}
}

// keepsUp fails unless the replay floor of the disk goes on moving as it takes writes, each after busy:
// at each of 12 checkpoints it has passed the manifest five back.
func (f *metaFollower) keepsUp(busy func()) {
	f.t.Helper()
	log := f.r.S.Log()
	manifests := []uint64{log.Manifest().LSN}
	for n := 0; len(manifests) < 12; n++ {
		if n == 4000 {
			f.t.Fatalf("%d checkpoints in %d writes", len(manifests), n)
		}
		busy()
		f.r.Write(storetest.Chunk(uint32(n%8)), 0, storetest.Fill(4*core.BlockSize, byte(n)), 0)
		f.r.Settle()
		m := log.Manifest().LSN
		if manifests[len(manifests)-1] == m {
			continue
		}
		manifests = append(manifests, m)
		if at := len(manifests) - 6; at >= 0 && log.ReplayFloor() < manifests[at] {
			f.t.Fatalf("after %d checkpoints, the newest at LSN %d, the replay floor is %d, before the one five back at %d",
				len(manifests)-1, m, log.ReplayFloor(), manifests[at])
		}
	}
}

func stuckFollower(t *testing.T) *metaFollower {
	f := &metaFollower{(&metaShards{t: t, cfg: shardReplay(), on: []int{1}, trio: true}).format(), 1}
	f.r.Settle()
	return f
}

// A follower that replaced an uncommitted tail with a snapshot, and hears nothing more of its group,
// lets go of the tail's place in the disk's log however long the group stays idle.
func TestAnIdleFollowerRestoredFromASnapshotLetsGoOfTheLog(t *testing.T) {
	f := stuckFollower(t)
	f.restoreOverTail()
	f.keepsUp(func() {})
	f.r.Restart()
	f.r.Settle()
	if last, _ := f.reps[1].a.Storage().LastIndex(); last != f.last || f.reps[1].a.Shard() == nil {
		t.Fatalf("the follower restarted holding %d of %d: %v", last, f.last, f.reps[1].a.Err())
	}
}

// The same follower while its leader writes as fast as the disk takes it, and once it stops.
func TestABusyFollowerRestoredFromASnapshotLetsGoOfTheLog(t *testing.T) {
	f := stuckFollower(t)
	f.restoreOverTail()
	f.keepsUp(func() {
		for range 4 {
			f.post(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 3, LogTerm: 3, Index: f.last, Commit: f.last,
				Entries: []raftpb.Entry{{Term: 3, Index: f.last + 1}}})
			f.last++
		}
	})
	f.keepsUp(func() {})
}
