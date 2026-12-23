package looptest

import (
	"fmt"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// snapshot sends the follower a snapshot fifty entries on, which it takes into its memtable, and
// returns its index.
func (f *metaFollower) snapshot() uint64 {
	f.last += 50
	f.send(raftpb.Message{Type: raftpb.MsgSnap, From: 2, Term: 2, Snapshot: &raftpb.Snapshot{Data: []byte{1},
		Metadata: raftpb.SnapshotMetadata{Index: f.last, Term: 2, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}})
	return f.last
}

// release mails the follower the ask for a flush held back, and holds none back after it.
func (f *metaFollower) release(held *raftshard.Mail) {
	f.r.Mail = f.mail
	f.mail(held)
	f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer})
}

// crashedAtEachStep runs the follower setup returns, whose leader last sent it a snapshot, to its end
// once for each step of the run, cutting the power there and restarting. It returns how many of the
// crashes came after the follower acknowledged the snapshot, and what the first restart that lost
// something acknowledged, or did not run, held.
func crashedAtEachStep(t *testing.T, setup func() *metaFollower) (acks int, lost string) {
	for k, idle := 0, false; !idle; k++ {
		if k == 3000 {
			t.Fatal("the run never went idle")
		}
		f := setup()
		for range k {
			if idle = !f.s.Step(); idle {
				break
			}
		}
		acked := f.acked
		if acked == f.last {
			acks++
		}
		f.sd.Crash(core.NewRand(uint64(k)))
		f.r.Reopen()
		f.r.Settle()
		a := f.reps[1].a
		if last, _ := a.Storage().LastIndex(); lost == "" && (last < acked || a.Shard() == nil || a.Err() != nil) {
			lost = fmt.Sprintf("crashed at step %d with %d acknowledged, the follower restarted holding %d, running %v, its error %v", k, acked, last, a.Shard() != nil, a.Err())
		}
	}
	return acks, lost
}

// A checkpoint fails for room and leaves the follower's memtable frozen, and its leader sends it a
// snapshot, which goes to the memtable after. The next checkpoint writes the frozen one alone.
func snapshotAfterAFailedCheckpoint(t *testing.T, plant func(*meta.RoundShard)) *metaFollower {
	f := newMetaFollower(t)
	if plant != nil {
		plant(f.reps[1].a)
	}
	held := f.failCheckpoint(f.commit)
	f.snapshot()
	f.release(held)
	return f
}

// Wherever the power is cut, the follower restarts holding all it acknowledged, the snapshot too.
func TestASnapshotAfterAFailedCheckpointIsAcknowledgedOnlyOnceSaved(t *testing.T) {
	acks, lost := crashedAtEachStep(t, func() *metaFollower { return snapshotAfterAFailedCheckpoint(t, nil) })
	if lost != "" || acks == 0 {
		t.Fatalf("%d crashes after the acknowledgement; %s", acks, lost)
	}
}

// A follower that takes any checkpoint after the snapshot for the one that saved it forgets it.
func TestASnapshotTakenAsSavedByAnyCheckpointIsLost(t *testing.T) {
	if _, lost := crashedAtEachStep(t, func() *metaFollower {
		return snapshotAfterAFailedCheckpoint(t, (*meta.RoundShard).PlantSnapAnyFlush)
	}); lost == "" {
		t.Fatal("no crash lost the snapshot with the bug planted")
	}
}
