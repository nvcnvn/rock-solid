package looptest

import (
	"errors"
	"os"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// failOnce takes the disk's room as the store asks for the next flush, and gives it back once that
// checkpoint failed. It returns the checkpoints that failed.
func (sh *metaShards) failOnce() *int {
	log, failed := sh.r.S.Log(), new(int)
	sh.r.Mail = func(m *raftshard.Mail) {
		switch {
		case m.Kind == raftshard.MailFlush && *failed == 0:
			log.SetNoRoom(true)
		case m.Kind == raftshard.MailFlushFailed:
			*failed++
			log.SetNoRoom(false)
		case m.Kind == raftshard.MailCheckpointed:
			log.SetNoRoom(false)
		}
		sh.mail(m)
	}
	return failed
}

// A replica that retains its share takes no Txn until a checkpoint compacts its log, and asks for one
// once. That one fails for room, and the next writes only the memtable it froze, which compacts the log
// too little. The replica takes Txns again though it asks for nothing more. A small share mailed by
// hand stands for a disk with many replicas.
func TestAFullReplicaWhoseCheckpointFailedTakesTxnsOnceThereIsRoom(t *testing.T) {
	sh := newMetaShards(t, smallSegments(), 1)
	sh.tick()
	rep, log, failed := sh.reps[1], sh.r.S.Log(), sh.failOnce()
	mail := sh.r.Mail
	sh.r.Mail = func(m *raftshard.Mail) {
		if m.Kind != raftshard.MailShare {
			mail(m)
		}
	}
	sh.lg.Send(1, loop.Mail{Shard: rep.a.ID(), Kind: loop.MailShare, Share: 2000})
	for n := 0; *failed == 0; n++ {
		if n == 200 {
			t.Fatal("no checkpoint failed")
		}
		sh.propose(1, 1, 600)
	}
	if log.CheckpointDue() {
		t.Fatal("a checkpoint is due by the log's bytes, so this shows nothing")
	}
	for n := 0; ; n++ {
		refused := len(rep.refused)
		sh.propose(1, 1, 60)
		if len(rep.refused) == refused {
			break
		}
		if n == 5 {
			t.Fatalf("the replica refused %d Txns after its disk had room again", n)
		}
		sh.write()
	}
}

// A full follower asked for a checkpoint, and its round fails for room before it hears that the
// checkpoint ended. It starts again in place and forgets that checkpoint's mark, so its log stays full,
// and as it takes no entry its commit never moves. It asks again all the same, and its log compacts.
func TestAFullReplicaStartedAgainInPlaceAsksForACheckpointAgain(t *testing.T) {
	f := newMetaFollower(t)
	a, log := f.reps[1].a, f.r.S.Log()
	// An entry of no Txn: its one byte is the replica's share. The replica asks as the entry lands, and
	// again once it is committed: the checkpoint that covers it is held back.
	at := f.last + 1
	var held []raftshard.Mail
	hold := false
	f.r.Mail = func(m *raftshard.Mail) {
		hold = hold || m.Kind == raftshard.MailFlush && a.Storage().HardState().Commit == at
		switch {
		case m.Kind == raftshard.MailShare:
		case hold && (len(held) > 0 || m.Kind == raftshard.MailCheckpointed):
			held = append(held, *m)
		default:
			f.mail(m)
		}
	}
	f.lg.Send(1, loop.Mail{Shard: a.ID(), Kind: loop.MailShare, Share: 1})
	f.send(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: 1, Index: f.last, Commit: at, Entries: []raftpb.Entry{{Term: 2, Index: at, Data: []byte{1}}}})
	before, term := a.Shard(), uint64(3)
	if len(held) == 0 || before.State().Applied() != at || a.Storage().Base().Index == at {
		t.Fatalf("%d mails held back, the follower applied to %d, want its log's end", len(held), before.State().Applied())
	}
	log.SetNoRoom(true)
	for ; a.Shard() == before; term++ {
		if term == 200 {
			t.Fatalf("the follower did not start again: %v", a.Err())
		}
		f.r.Write(storetest.Chunk(100), 0, storetest.Fill(32<<10, 3), 0)
		f.send(raftpb.Message{Type: raftpb.MsgHeartbeat, From: 2, Term: term})
	}
	log.SetNoRoom(false)
	for i := range held {
		f.mail(&held[i])
	}
	f.r.Mail = func(m *raftshard.Mail) {
		if m.Kind != raftshard.MailShare {
			f.mail(m)
		}
	}
	f.send(raftpb.Message{Type: raftpb.MsgHeartbeat, From: 2, Term: term, Commit: at})
	for range 5 {
		f.write()
	}
	if a.Err() != nil || a.Storage().Base().Index != at {
		t.Fatalf("the follower's log starts at %d, want %d, its error %v", a.Storage().Base().Index, at, a.Err())
	}
}

// A follower's snapshot waits for a checkpoint, which fails for room. The follower writes nothing until
// its snapshot is saved, and nobody else does. Once a segment is free, which the store hears of in a
// call of its own, it saves the snapshot with no write to wait for.
func TestASnapshotWhoseCheckpointFailedIsSavedOnAnIdleDisk(t *testing.T) {
	runs := 0
	for before := range 12 {
		f := newMetaFollower(t)
		for range before {
			f.r.S.RemoteFull()
			f.commit()
		}
		failed := f.failOnce()
		f.snapshot()
		if *failed == 0 {
			continue
		}
		runs++
		f.r.OnLog(f.loops[1].Context(), nil)
		f.wake(1)
		if f.acked != f.last {
			t.Errorf("after %d checkpoints: the snapshot at %d is not saved, %d acknowledged, with %d segments free", before, f.last, f.acked, f.r.S.Log().FreeSegments())
		}
	}
	if runs == 0 {
		t.Fatal("no checkpoint failed")
	}
}

// A disk with no free segment and a checkpoint due takes two chunk writes that overlap, a metadata
// replica on its own loop. The replica replies to each ask for a flush, for which the loop calls the
// store again within the pass, so a store that began a failing checkpoint in every call would never
// leave it.
func TestAFailingCheckpointIsBegunOnceInAPass(t *testing.T) {
	failed := 0
	for before := range 24 {
		cfg := smallSegments()
		cfg.Log.MaxReplayBytes = 16 * core.BlockSize
		f := &metaFollower{(&metaShards{t: t, cfg: cfg, on: []int{1}, trio: true}).format(), 1}
		f.r.Settle()
		asks := 0
		f.r.Mail = func(m *raftshard.Mail) {
			switch m.Kind {
			case raftshard.MailFlush:
				if asks++; asks > 1 {
					t.Fatalf("after %d writes: %d checkpoints begun in one pass", before, asks)
				}
			case raftshard.MailFlushFailed:
				failed++
			}
			f.mail(m)
		}
		for range before {
			f.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 7), 0)
			for asks = 0; f.s.Step(); asks = 0 {
			}
		}
		f.r.S.Log().SetNoRoom(true)
		for range 6 {
			for c := range uint32(2) {
				f.r.Write(storetest.Chunk(1+c), 0, storetest.Fill(core.BlockSize, 9), 0)
			}
			asks = 0
			for f.s.Step() {
				asks = 0
			}
		}
	}
	if failed == 0 {
		t.Fatal("no checkpoint failed")
	}
}

// A checkpoint fails for room once the replica's first piece is durable, its run not whole. The replica
// alone knows that its tree keeps none of it, and says so, and the log gives the piece's room back.
func TestThePiecesOfARunLeftUnfinishedGiveTheirRoomBack(t *testing.T) {
	sh := newMetaShards(t, smallSegments(), 1)
	sh.tick()
	sh.propose(1, 8, 600)
	log, failed := sh.r.S.Log(), 0
	var piece uint32
	sh.r.Mail = func(m *raftshard.Mail) {
		switch {
		case m.Kind == raftshard.MailPiece && piece == 0:
			piece = m.Ref.Segment
			log.SetNoRoom(true)
		case m.Kind == raftshard.MailFlushFailed:
			failed++
			log.SetNoRoom(false)
		}
		sh.mail(m)
	}
	sh.r.S.RemoteFull()
	sh.write()
	for range 12 {
		sh.r.S.RemoteFull()
		sh.write()
	}
	if failed != 1 || piece == 0 {
		t.Fatalf("%d checkpoints failed, the first piece in segment %d", failed, piece)
	}
	if segs := sh.leaked(); len(segs) > 0 {
		t.Fatalf("the log counts run pieces live in segments %v, where no tree keeps one; the unfinished run's first is in %d", segs, piece)
	}
}

// A replica whose rounds do not read back stops with the words the operator's guide quotes.
func TestAReplicaWhoseLogDoesNotReadBackSaysSoInTheGuidesWords(t *testing.T) {
	const words = "the log it saved on this disk can't be read back whole"
	guide, err := os.ReadFile("../../../docs/operator/how-to/troubleshoot.md")
	if err != nil || !strings.Contains(string(guide), words) {
		t.Fatalf("the guide does not quote %q: %v", words, err)
	}
	sh := newMetaShards(t, smallSegments(), 1)
	sh.tick()
	sh.r.Mail = func(m *raftshard.Mail) {
		if m.Kind == raftshard.MailReplayed {
			m.Data = m.Data[:len(m.Data)/2]
		}
		sh.mail(m)
	}
	sh.r.Restart()
	sh.r.Settle()
	if err := sh.reps[1].a.Err(); !errors.Is(err, raftshard.ErrBadRound) || !strings.Contains(err.Error(), words) {
		t.Fatalf("the replica stopped with %v, want %q", err, words)
	}
}
