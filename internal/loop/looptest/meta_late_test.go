package looptest

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// fullDiskBytes cuts the disk into segments of four blocks, so that nearly every piece needs one.
const fullDiskBytes = 16 << 20

// smallSegments is roomConfig for a disk of small segments, so that a checkpoint soon needs one.
func smallSegments() chunkstore.Config {
	cfg := roomConfig()
	cfg.Log = disklog.DefaultConfig().ScaledTo(fullDiskBytes)
	cfg.Log.Check = true
	return cfg
}

func (sh *metaShards) write() {
	sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 7), 0)
	sh.r.Settle()
}

// lateReply runs two replicas on one disk, before checkpoints in. One checkpoint fails for room once
// the replica on loop 0 wrote its run whole, and the next while that replica's word that it has
// nothing more to write is on its way. The third begins with no record durable since, so at the same
// base, and hears that word before the replica hears of it. The other replica is then removed, for
// which a step checkpoint names the first with what its log now keeps, and the disk restarts from
// that one. It returns whether the run got so far, and what the first replica lost.
func lateReply(t *testing.T, before int, plant bool) (ran bool, lost string) {
	cfg := smallSegments()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	sh := newMetaShards(t, cfg, 0, 1)
	sh.tick()
	rep, log := sh.reps[0], sh.r.S.Log()
	if plant {
		sh.r.S.RaftHost().PlantBaseNumbers()
	}
	var pieces, late []loop.Reply
	var asks []raftshard.Mail
	failed, manifests := 0, 0
	holdPieces, holdLate, slow := false, false, false
	sh.heard = func(r loop.Reply) bool {
		switch {
		case r.Kind != loop.ReplyPiece:
		case holdPieces && r.Owner == metaOwner(1) && len(r.Data) > 0:
			pieces = append(pieces, r)
			return true
		case holdLate && r.Owner == metaOwner(0):
			late = append(late, r)
			return true
		}
		return false
	}
	sh.r.Mail = func(m *raftshard.Mail) {
		if m.Loop == 0 {
			switch m.Kind {
			case raftshard.MailFlushFailed:
				failed++
			case raftshard.MailCheckpointed:
				manifests++
			}
			if slow {
				asks = append(asks, *m)
				return
			}
		}
		sh.mail(m)
	}
	pass := func() {
		sh.r.OnLog(sh.loops[1].Context(), nil)
		for range 2 {
			sh.wake(1)
			sh.wake(0)
		}
	}
	// fail hands the store the pieces held back, one at a time, until one finds no room.
	fail := func() bool {
		log.SetNoRoom(true)
		defer log.SetNoRoom(false)
		for was := failed; failed == was; {
			if len(pieces) == 0 {
				return false
			}
			r := pieces[0]
			pieces = pieces[1:]
			sh.reply(r)
			pass()
		}
		pieces = nil
		return true
	}
	for range before {
		sh.r.S.RemoteFull()
		sh.write()
		pass()
	}
	holdPieces = true
	sh.propose(1, 8, 600)
	sh.propose(0, 2, 60)
	sh.r.S.RemoteFull()
	pass()
	if !fail() {
		return false, ""
	}
	sh.propose(1, 1, 60)
	holdLate = true
	sh.r.S.RemoteFull()
	pass()
	if len(late) != 1 || len(late[0].Data) > 0 || !fail() {
		return false, ""
	}
	holdLate, slow = false, true
	base, was := log.DurableLSN(), manifests
	sh.r.S.RemoteFull()
	log.Hold()
	sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 7), 0)
	if log.DurableLSN() != base || len(asks) == 0 && log.CheckpointDue() {
		return false, ""
	}
	pass()
	sh.reply(late[0])
	holdPieces = false
	for _, r := range pieces {
		sh.reply(r)
	}
	pass()
	slow = false
	for i := range asks {
		sh.mail(&asks[i])
	}
	pass()
	pass()
	if manifests == was {
		t.Fatalf("after %d checkpoints: the third one, begun with room, never ended", before)
	}
	gone := sh.reps[1].a
	sh.on, sh.reps[1] = []int{0}, nil
	gone.Remove(sh.loops[1].Context(), nil)
	sh.wake(0)
	sh.r.OnLog(sh.loops[1].Context(), nil)
	sh.r.Settle()
	for named := log.Manifest().LSN; log.NamedLSN() < named; {
		sh.write()
	}
	sh.r.Restart()
	rep = sh.reps[0]
	if err := rep.a.Err(); err != nil {
		return true, err.Error()
	}
	sh.tick()
	for tok, key := range rep.keys {
		if err, ok := rep.answers[tok]; ok && err == nil {
			if _, ok := rep.a.Shard().State().Tree().Get(key); !ok {
				return true, fmt.Sprintf("Txn %d", tok)
			}
		}
	}
	return true, ""
}

// A replica's late word on a checkpoint that failed does not end the next one, whose manifest names
// every run the replica wrote: a restart from it holds each Txn the replica answered. With the two
// checkpoints under one number, it does end it, and the replica does not come back whole.
func TestALateReplyToAFailedCheckpointLosesNothing(t *testing.T) {
	runs, planted := 0, 0
	for before := range 8 {
		ran, lost := lateReply(t, before, false)
		if lost != "" {
			t.Errorf("after %d checkpoints: the restarted replica lost %s", before, lost)
		}
		if ran {
			runs++
		}
		if _, lost := lateReply(t, before, true); lost != "" {
			planted++
		}
	}
	if runs == 0 || planted == 0 {
		t.Fatalf("%d runs got to the third checkpoint, and %d lost something with the bug planted, want some of each", runs, planted)
	}
	t.Logf("%d runs got to the third checkpoint, %d lost something with the bug planted", runs, planted)
}
