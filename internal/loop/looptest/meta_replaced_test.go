package looptest

import (
	"errors"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// failRound has the follower's next round fail for room, n times in a row, each started again in place.
func (f *metaFollower) failRound(times int) {
	t, log := f.t, f.r.S.Log()
	log.SetNoRoom(true)
	for n := 0; ; n++ {
		id := f.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, byte(n)), 0)
		f.r.Settle()
		if reply, _ := f.r.Reply(id); errors.Is(reply.Err, disklog.ErrNoSpace) {
			break
		} else if reply.Err != nil || n == 1000 {
			t.Fatalf("write %d answered %v", n, reply.Err)
		}
	}
	for i := range times {
		before := f.reps[1].a.Shard()
		f.send(raftpb.Message{Type: raftpb.MsgHeartbeat, From: 2, Term: uint64(3 + i)})
		f.r.Punch(storetest.Chunk(uint32(100+i)), 0, core.ChunkSize, 0)
		f.wake(1)
		if f.reps[1].a.Shard() == before || f.reps[1].a.Err() != nil {
			t.Fatalf("restart %d in place did not happen: %v", i, f.reps[1].a.Err())
		}
	}
	log.SetNoRoom(false)
}

// replaced has the follower hold nine entries its group never commits, in its one round, a checkpoint past
// them end, and its next rounds fail for room, each starting it again in place. Its next is a snapshot that
// replaces the entries, and the mail that a checkpoint begun before it ended, and all after, comes late.
func replaced(t *testing.T, fails int) *metaFollower {
	f := newMetaFollower(t)
	data := append([]byte{1, 0, 1, byte(meta.OpPut), 2, 1, 't', 32}, make([]byte, 32)...)
	var ents []raftpb.Entry
	for i := uint64(2); i <= 10; i++ {
		e := raftpb.Entry{Term: 2, Index: i}
		if i == 2 {
			e.Data = data
		}
		ents = append(ents, e)
	}
	f.send(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: 1, Index: 1, Commit: 1, Entries: ents})
	if f.acked != 10 {
		t.Fatalf("acked %d", f.acked)
	}
	m := f.r.S.Log().Manifest().LSN
	f.r.S.RemoteFull()
	f.write()
	if f.r.S.Log().Manifest().LSN == m {
		t.Fatal("no checkpoint A")
	}
	f.failRound(fails)
	if last, _ := f.reps[1].a.Storage().LastIndex(); last != 10 {
		t.Fatalf("after the restart it holds %d", last)
	}
	// B's manifest mail, and all mail after it, is late.
	var held []raftshard.Mail
	f.r.Mail = func(m *raftshard.Mail) {
		if len(held) > 0 || m.Kind == raftshard.MailCheckpointed {
			held = append(held, *m)
			return
		}
		f.mail(m)
	}
	f.r.S.RemoteFull()
	f.write()
	if len(held) == 0 {
		t.Fatal("no checkpoint B")
	}
	f.last, f.acked = 8, 0
	f.send(raftpb.Message{Type: raftpb.MsgSnap, From: 2, Term: 9, Snapshot: &raftpb.Snapshot{Data: []byte{1},
		Metadata: raftpb.SnapshotMetadata{Index: 8, Term: 9, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}})
	if f.acked != 0 {
		t.Fatalf("acknowledged %d before saved", f.acked)
	}
	f.r.Mail = f.mail
	for i := range held {
		f.mail(&held[i])
	}
	f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer})
	return f
}

func replacedCrashed(t *testing.T, setup func() *metaFollower) {
	bad, acks, shown, steps := 0, 0, "", 0
	for k, idle := 0, false; !idle; k++ {
		f := setup()
		for range k {
			if idle = !f.s.Step(); idle {
				break
			}
		}
		acked := f.acked
		if acked == 8 {
			acks++
		}
		f.sd.Crash(core.NewRand(uint64(k)))
		f.r.Reopen()
		f.r.Settle()
		a := f.reps[1].a
		steps++
		if a.Shard() != nil {
			f.ticking = true
			f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
			for range 200 {
				f.s.Step()
			}
			f.ticking = false
			f.r.Settle()
		}
		if a.Shard() == nil || a.Err() != nil {
			t.Fatalf("step %d: not running: %v", k, a.Err())
		}
		_, got := a.Shard().State().Tree().Get([]byte("\x01t"))
		last, _ := a.Storage().LastIndex()
		applied, _ := a.Shard().Applied()
		if got || last < acked {
			bad++
			if shown == "" {
				hs := a.Storage().HardState()
				t.Logf("step %d: acked %d applied %d last %d hs %+v uncommitted put applied %v", k, acked, applied, last, hs, got)
				shown = "x"
			}
		}
	}
	t.Logf("%d crash points, %d after the ack, %d restarted with replaced entries committed", steps, acks, bad)
	if bad > 0 || acks == 0 {
		t.Fail()
	}
}

// Wherever the power is cut once the checkpoint begun before the snapshot ends, the follower restarts with
// no entry the snapshot replaced taken as committed.
func TestAFollowerStartedAgainInPlaceCrashedAtEachStepCommitsNoReplacedEntry(t *testing.T) {
	replacedCrashed(t, func() *metaFollower { return replaced(t, 1) })
}

// Once the follower acknowledged the snapshot of term 9, a crash and a restart: it votes for no candidate
// whose log ends in term 3, which lacks what the snapshot holds.
func TestAFollowerStartedAgainInPlaceRefusesALogWithoutTheSnapshotItAcknowledged(t *testing.T) {
	f := replaced(t, 1)
	f.r.Settle()
	if f.acked != 8 {
		t.Fatalf("acked %d", f.acked)
	}
	f.r.Restart()
	f.r.Settle()
	f.sent, f.ticking = nil, true
	f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
	for n := 0; n < 1_000_000 && f.s.Step(); n++ {
		if n%1000 == 0 {
			f.post(raftpb.Message{Type: raftpb.MsgVote, From: 3, Term: 40, LogTerm: 3, Index: 5})
			for _, m := range f.sent {
				if m.Type == raftpb.MsgVoteResp && m.To == 3 {
					if !m.Reject {
						last, _ := f.reps[1].a.Storage().LastIndex()
						term, _ := f.reps[1].a.Storage().Term(last)
						t.Fatalf("voted for a log without what it acknowledged: %+v; its own ends at %d of term %d", m, last, term)
					}
					return
				}
			}
		}
	}
	t.Fatal("no answer")
}
