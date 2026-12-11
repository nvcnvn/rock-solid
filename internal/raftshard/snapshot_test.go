package raftshard

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

// B's round holds the commit of the joint entry when a snapshot comes from A, which left the joint
// configuration with C and D and compacted past the leave. Once the group settles, B ends in A's
// configuration, and etcd-raft counts B's votes and quorums in that same configuration.
func TestASnapshotThatComesWhileARoundHoldsAConfigurationChangeLeavesOneConfiguration(t *testing.T) {
	n, joint := swapNet(t)
	n.settleKeeping(func(e envelope) bool {
		if e.from == rC || e.to == rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.to != rB || m.Commit < joint
	})
	term := n.term(rA)
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgApp, From: 1, To: 2, Term: term, Index: joint, LogTerm: term, Commit: joint})
	for range 5 {
		n.heartbeat(rB)
	}
	left := raftpb.ConfState{Voters: []uint64{1, 2, 4}}
	if c := n.conf(rA); !slices.Equal(sorted(c.Voters), left.Voters) || len(c.VotersOutgoing) != 0 {
		t.Fatalf("A is in %+v once C and D answer, want it out of the joint configuration", c)
	}
	n.snapshot(rA)
	snap, err := n.r[rA].st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgSnap, From: 1, To: 2, Term: term, Snapshot: &snap})
	n.durable(rB)
	for range 5 {
		n.heartbeat()
	}
	b := n.r[rB].s
	cfg := b.rn.Status().Config
	if c := n.conf(rB); !slices.Equal(sorted(c.Voters), left.Voters) || len(c.VotersOutgoing) != 0 || !slices.Equal(cfg.Voters[0].Slice(), left.Voters) || len(cfg.Voters[1]) != 0 {
		t.Fatalf("B applied %+v and etcd-raft counts it in %v, want both voters 1, 2, 4 out of the joint configuration", c, cfg)
	}
}

// B applied the joint configuration and its round holds the commit of the leave when a snapshot
// comes from A, which left the joint configuration and applied past it: the case of seed 57008.
func TestASnapshotThatComesWhileARoundHoldsTheLeaveLeavesOneConfiguration(t *testing.T) {
	n, joint := swapNet(t)
	n.settleKeeping(func(e envelope) bool {
		m, raft := n.message(e)
		return !raft || e.to != rB || m.Commit <= joint
	})
	if c := n.conf(rB); len(c.VotersOutgoing) == 0 {
		t.Fatalf("B is in %+v, want it joint", c)
	}
	a := n.r[rA]
	leave, _ := n.r[rB].st.LastIndex()
	if leave <= joint || n.r[rB].st.HardState().Commit >= leave {
		t.Fatalf("B holds up to %d, commit %d, joint at %d", leave, n.r[rB].st.HardState().Commit, joint)
	}
	n.propose(rA, []byte("past the leave"))
	n.settleWithout(rB)
	term := n.term(rA)
	lt, _ := a.st.Term(leave)
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgApp, From: 1, To: 2, Term: term, Index: leave, LogTerm: lt, Commit: leave})
	if n.r[rB].flush == 0 {
		t.Fatal("the commit of the leave took no round on B")
	}
	n.snapshot(rA)
	snap, err := a.st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Metadata.Index <= leave {
		t.Fatalf("A's snapshot is at %d, not past the leave at %d", snap.Metadata.Index, leave)
	}
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgSnap, From: 1, To: 2, Term: term, Snapshot: &snap})
	n.durable(rB)
	for range 5 {
		n.heartbeat()
	}
	left := []uint64{1, 2, 4}
	cfg := n.r[rB].s.rn.Status().Config
	if c := n.conf(rB); !slices.Equal(sorted(c.Voters), left) || len(c.VotersOutgoing) != 0 || !slices.Equal(cfg.Voters[0].Slice(), left) || len(cfg.Voters[1]) != 0 {
		t.Fatalf("B applied %+v and etcd-raft counts it in %v, want both voters 1, 2, 4 out of the joint configuration", c, cfg)
	}
}

// B's round holds normal committed entries when a snapshot comes from A: B hands them over before
// the snapshot, and ends at the snapshot.
func TestASnapshotThatComesWhileARoundHoldsNormalEntriesAppliesInOrder(t *testing.T) {
	n, _ := swapNet(t)
	n.settle()
	a, b := n.r[rA], n.r[rB]
	x, _ := a.st.LastIndex()
	x++
	n.propose(rA, []byte("x"))
	n.propose(rA, []byte("y"))
	n.settleKeeping(func(e envelope) bool {
		m, raft := n.message(e)
		return e.to != rB || raft && m.Type == raftpb.MsgApp && m.Commit < x && (len(m.Entries) == 0 || m.Entries[len(m.Entries)-1].Index <= x)
	})
	if l, _ := b.st.LastIndex(); l != x {
		t.Fatalf("B holds up to %d, want %d", l, x)
	}
	ys, _ := a.st.Entries(x+1, x+2, 1<<20)
	term := n.term(rA)
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgApp, From: 1, To: 2, Term: term, Index: x, LogTerm: term, Commit: x, Entries: ys})
	if b.flush == 0 || len(b.s.rd.CommittedEntries) == 0 {
		t.Fatalf("B's round %d holds committed %v", b.flush, b.s.rd.CommittedEntries)
	}
	n.propose(rA, []byte("z"))
	n.settleWithout(rB)
	n.snapshot(rA)
	snap, err := a.st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	before := len(b.applied)
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgSnap, From: 1, To: 2, Term: term, Snapshot: &snap})
	if c := b.s.rn.Status().Commit; b.flush == 0 || c != snap.Metadata.Index {
		t.Fatalf("B's etcd-raft commits %d with round %d in flight, want the snapshot restored at %d", c, b.flush, snap.Metadata.Index)
	}
	n.durable(rB)
	if len(b.applied) == before || b.applied[len(b.applied)-1].Index != x {
		t.Fatalf("B handed over %v once its round went durable, want through %d", b.applied[before:], x)
	}
	n.settle()
	if idx, _ := b.s.Applied(); idx < snap.Metadata.Index || b.snaps == 0 {
		t.Fatalf("B applied through %d with %d snapshots, want the snapshot at %d", idx, b.snaps, snap.Metadata.Index)
	}
}
