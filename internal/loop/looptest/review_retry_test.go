package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// review: a replica that retains its share asks for a checkpoint once for each commit it applies, and
// takes no entry until one compacts its log. That checkpoint fails for room, then there is room, and
// the next one ends. It wrote the memtable the failed one froze, so the log compacts only to that
// one's mark (#450), the replica still retains its share, and nobody asks for one more: its commit
// cannot move, as it takes no entry. It refuses every Txn, though the disk has room and takes writes,
// until max_replay_bytes of others' log make a checkpoint due. A share mailed small stands for a disk
// with many replicas, whose shares are far below max_replay_bytes.
func TestReviewAFullReplicaWhoseCheckpointFailedTakesTxnsOnceThereIsRoom(t *testing.T) {
	fullAfterAFailedCheckpoint(t, false)
}

// review: with the rule of #450 taken out the first checkpoint that ends compacts past what the full
// replica retains, so its wait came with that rule.
func TestReviewBefore450AFullReplicaWaitedForNoSecondCheckpoint(t *testing.T) {
	fullAfterAFailedCheckpoint(t, true)
}

func fullAfterAFailedCheckpoint(t *testing.T, plant bool) {
	cfg := smallSegments()
	sh := newMetaShards(t, cfg, 1)
	sh.tick()
	rep, log := sh.reps[1], sh.r.S.Log()
	if plant {
		rep.a.PlantMarkNewest()
	}
	failed, begun, ended := 0, 0, 0
	sh.r.Mail = func(m *raftshard.Mail) {
		switch m.Kind {
		case raftshard.MailFlush:
			if failed == 0 {
				log.SetNoRoom(true)
			} else {
				begun++
			}
		case raftshard.MailFlushFailed:
			failed++
			log.SetNoRoom(false)
		case raftshard.MailCheckpointed:
			log.SetNoRoom(false)
			if failed > 0 {
				ended++
			}
		case raftshard.MailShare:
			return
		}
		sh.mail(m)
	}
	sh.lg.Send(1, loop.Mail{Shard: rep.a.ID(), Kind: loop.MailShare, Share: 2000})
	for n := 0; failed == 0; n++ {
		if n == 200 {
			t.Fatal("no checkpoint failed")
		}
		sh.propose(1, 1, 600)
	}
	if log.CheckpointDue() {
		t.Fatal("a checkpoint is due by bytes, so this shows nothing")
	}
	refused, writes := len(rep.refused), 0
	for {
		was := len(rep.refused)
		sh.propose(1, 1, 60)
		if len(rep.refused) == was {
			break
		}
		if sh.write(); writes == 2000 {
			break
		}
		writes++
	}
	t.Logf("a flush failed, with %d segments free since; %d chunk writes (%d KiB of data, max_replay_bytes %d KiB) before the replica took a Txn; %d refused in between; %d checkpoints begun and %d ended since the failure",
		log.FreeSegments(), writes, writes*4, cfg.Log.MaxReplayBytes>>10, len(rep.refused)-refused, begun, ended)
	if writes > 5 {
		t.Errorf("the replica refused %d Txns after its disk had room again", len(rep.refused)-refused)
	}
}

// review: a follower's snapshot waits for a checkpoint, which fails for room; then there is room and
// the disk is idle. The store begins the next only after a round is durable, or with an item waiting,
// and the follower writes none until its snapshot is saved.
func TestReviewASnapshotWhoseCheckpointFailedIsSavedOnAnIdleDisk(t *testing.T) {
	runs, stuck := 0, 0
	for before := range 12 {
		f := newMetaFollower(t)
		for range before {
			f.r.S.RemoteFull()
			f.commit()
		}
		log, failed := f.r.S.Log(), 0
		f.r.Mail = func(m *raftshard.Mail) {
			if m.Kind == raftshard.MailFlush && failed == 0 {
				log.SetNoRoom(true)
			}
			if m.Kind == raftshard.MailFlushFailed {
				failed++
				log.SetNoRoom(false)
			}
			f.mail(m)
		}
		f.snapshot()
		if failed == 0 {
			continue
		}
		runs++
		f.ticking = true
		f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
		from := f.loops[1].Context().Now
		for range 20_000 {
			f.s.Step()
		}
		f.ticking = false
		f.r.Settle()
		if f.acked == f.last {
			continue
		}
		stuck++
		idle, writes := (f.loops[1].Context().Now-from)/1_000_000, 0
		for ; f.acked < f.last && writes < 50; writes++ {
			f.write()
		}
		t.Logf("after %d checkpoints: the snapshot is not saved in %d s on an idle disk with %d segments free; %d chunk writes later it is: %v",
			before, idle, log.FreeSegments(), writes, f.acked == f.last)
	}
	if runs == 0 {
		t.Fatal("no checkpoint failed")
	}
	if stuck > 0 {
		t.Errorf("%d of %d snapshots wait on an idle disk that has room", stuck, runs)
	}
}
