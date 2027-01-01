package raftshard

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A follower takes one round, an append its group never commits. Its next round fails for room, so it
// starts again in place, and its first round then is a later leader's snapshot that replaces the append,
// durable but in no run a restart would load. A checkpoint ends that wrote what was there before the
// snapshot. A restart on its runs holds what the follower held then: its hard state and its entries, none
// of them committed.
func TestAFollowerStartedAgainInPlaceKeepsItsLogUntilItsSnapshotIsSaved(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	ctx := &core.Context{Pool: pool}
	st := NewStorage()
	conf := raftpb.ConfState{Voters: []uint64{1, 2, 3}}
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: conf}}); err != nil {
		t.Fatal(err)
	}
	boot := st.Base()
	rs := NewRounds(3, st, 1<<20)
	var lsn uint64
	var live []landedBlob
	start := func() *Shard {
		s, err := New(testConfig(3, 0, st, 1))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	step := func(s *Shard, m raftpb.Message) (uint64, []landedBlob) {
		t.Helper()
		var out Output
		m.From, m.To = 2, 1
		if err := s.rn.Step(m); err != nil {
			t.Fatal(err)
		}
		if s.ready(ctx, &out); out.Flush == 0 {
			t.Fatalf("%v made no round", m.Type)
		}
		rd := out.Round
		rd.Runs = rd.Snapshot.Metadata.Index != 0
		rs.Write(out.Flush, &rd)
		items, err := rs.Ready(pool, nil)
		if err != nil || len(items) == 0 {
			t.Fatalf("%d blobs, %v", len(items), err)
		}
		return out.Flush, landed(pool, items, &lsn)
	}
	durable := func(blobs []landedBlob) {
		t.Helper()
		if _, err := rs.Durable(nil, refsOf(blobs)); err != nil {
			t.Fatal(err)
		}
		live = append(live, blobs...)
	}

	s := start()
	round, blobs := step(s, raftpb.Message{Type: raftpb.MsgApp, Term: 2, Index: 1, LogTerm: 1, Commit: 1, Entries: entries(2, 9, 2, 100)})
	durable(blobs)
	s.Durable(ctx, round, &Output{})
	held := st.HardState()
	step(s, raftpb.Message{Type: raftpb.MsgHeartbeat, Term: 3})
	if _, err := rs.Durable(disklog.ErrNoSpace, nil); err == nil {
		t.Fatal("the round did not fail")
	}
	_, blobs = step(start(), raftpb.Message{Type: raftpb.MsgSnap, Term: 4, Snapshot: &raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 8, Term: 4, ConfState: conf}}})
	durable(blobs)
	for rs.Rewrite(lsn); rs.HasReady(); {
		items, err := rs.Ready(pool, nil)
		if err != nil || len(items) == 0 {
			t.Fatalf("%d blobs, %v", len(items), err)
		}
		durable(landed(pool, items, &lsn))
	}

	dead, again := rs.Dead(nil), NewStorage()
	if err := again.ApplySnapshot(raftpb.Snapshot{Metadata: boot}); err != nil {
		t.Fatal(err)
	}
	rs2 := NewRounds(3, again, 1<<20)
	for _, b := range live {
		if slices.Contains(dead, b.ref) {
			continue
		}
		if err := rs2.Replay(b.ref, b.kind, b.data); err != nil {
			t.Fatal(err)
		}
	}
	rs2.Replayed()
	if last, _ := again.LastIndex(); last != 10 || again.HardState() != held {
		t.Fatalf("restarted without the snapshot, the follower holds entries to %d under hard state %+v, want 10 under %+v", last, again.HardState(), held)
	}
}
