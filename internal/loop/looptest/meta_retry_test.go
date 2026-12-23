package looptest

import (
	"errors"
	"os"
	"strings"
	"testing"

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
