package looptest

import (
	"errors"
	"fmt"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A MetaStore replica on the device loop proposing a Txn with each chunk write that fills its
// disk's log has a round failed when the store's stall finds no victim. The failure reaches the
// replica, which answers each Txn it held dropped and starts again from its storage and state, as
// a process restart restores it: it neither waits on its failed round for good nor stops with its
// replay LSN pinning the replay floor (stack117 review F1).
func TestAMetaShardWhoseRoundFailsForRoomStartsAgain(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log = disklog.DefaultConfig().ScaledTo(storetest.DiskBytes)
	cfg.Log.Check = true
	sh := newMetaShards(t, cfg, 1)
	sh.tick()
	sh.propose(1, 4, 600)
	rep := sh.reps[1]
	before := rep.a.Shard()
	data := storetest.Fill(32<<10, 7)
	per := core.ChunkSize / len(data)
	for n := 0; !dropped(rep); n++ {
		if n == 2*int(storetest.DiskBytes)/len(data) {
			t.Fatalf("no round of the replica failed for room; %d of %d Txns answered", len(rep.answers), len(rep.keys))
		}
		rep.next++
		rep.keys[rep.next] = []byte(fmt.Sprintf("\x01k%06d", rep.next))
		rep.pending = append(rep.pending, rep.next)
		sh.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer, IO: 600})
		id := sh.r.Write(storetest.Chunk(uint32(100+n/per)), uint32(n%per*len(data)), data, 0)
		sh.r.Settle()
		if reply, _ := sh.r.Reply(id); reply.Err != nil && !errors.Is(reply.Err, disklog.ErrNoSpace) {
			t.Fatalf("write %d: %v", n, reply.Err)
		}
		if waiting := len(rep.keys) - len(rep.answers) - len(rep.refused); waiting > 8 {
			t.Fatalf("%d Txns wait unanswered; the replica's round is in flight %v, its error %v", waiting, rep.a.Shard().Raft().Flushing(), rep.a.Err())
		}
	}
	if waiting := len(rep.keys) - len(rep.answers) - len(rep.refused); waiting > 0 {
		t.Fatalf("%d Txns wait unanswered once a round failed", waiting)
	}
	if err := rep.a.Err(); err != nil {
		t.Fatalf("the replica stopped with %v", err)
	}
	if rep.a.Shard() == before || rep.a.Shard().Raft().Flushing() {
		t.Fatal("the replica did not start again with no round in flight")
	}
}

func dropped(rep *metaRep) bool {
	for _, err := range rep.answers {
		if errors.Is(err, raft.ErrProposalDropped) {
			return true
		}
	}
	return false
}

// A new MetaStore replica whose boot round is durable is told a due checkpoint's manifest names
// it only once its disk is full, so its name round fails for room. It writes the round again,
// counting each failure for its device's facts, rather than stop, which would leave its boot round's replay LSN pinning the floor until a
// process restart (floorf1 review F1).
func TestAMetaReplicaWhoseNameRoundFailsForRoomWritesItAgain(t *testing.T) {
	sh := newMetaShards(t, roomConfig(), 1)
	var held []raftshard.Mail
	hold := true
	sh.r.Mail = func(m *raftshard.Mail) {
		if hold && m.Kind == raftshard.MailCheckpointed {
			held = append(held, *m)
			return
		}
		sh.mail(m)
	}
	sh.r.Settle()
	rep := sh.reps[1]
	if len(held) == 0 || rep.a.Shard() != nil {
		t.Fatalf("%d checkpoints held back, the replica started %v", len(held), rep.a.Shard() != nil)
	}
	fillToNoSpace(t, sh.r)
	hold = false
	for i := range held {
		sh.mail(&held[i])
	}
	sh.wake(1)
	log := sh.r.S.Log()
	if rep.a.Shard() != nil || !log.Stalled() {
		t.Fatalf("the name round did not wait for room: started %v", rep.a.Shard() != nil)
	}
	for c := range 2 {
		// The punch fails for room on this full disk too: it only makes the store pass that fails
		// the stalled round.
		sh.r.Punch(storetest.Chunk(uint32(100+c)), 0, core.ChunkSize, 0)
		sh.wake(1)
		if err := rep.a.Err(); err != nil {
			t.Fatalf("the replica stopped with %v", err)
		}
		if !log.Stalled() || rep.a.NamingRetries() != uint32(c+1) {
			t.Fatalf("the name round failed for room was not written again: %d items queued, %d retries", log.Queued(), rep.a.NamingRetries())
		}
	}
}

// A new MetaStore replica placed on a full disk has its boot round failed for room: it stops with
// ErrNoSpace, which its device's facts report as the replica's error, holding nothing on the disk,
// and its leader replaces it as a voter that never started (Control.countStuck).
func TestAMetaReplicaWhoseBootRoundFailsForRoomStops(t *testing.T) {
	sh := newMetaShards(t, roomConfig())
	fillToNoSpace(t, sh.r)
	sh.on = []int{1}
	sh.opened(sh.r.S, false)
	sh.wake(1)
	sh.r.Punch(storetest.Chunk(100), 0, core.ChunkSize, 0)
	sh.wake(1)
	if a := sh.reps[1].a; a.Shard() != nil || !errors.Is(a.Err(), disklog.ErrNoSpace) {
		t.Fatalf("the replica started %v, stopped with %v", a.Shard() != nil, a.Err())
	}
}

// roomConfig is a store's settings for a disk filled to no room: the default log scaled to it.
func roomConfig() chunkstore.Config {
	cfg := storetest.Config()
	cfg.Log = disklog.DefaultConfig().ScaledTo(storetest.DiskBytes)
	cfg.Log.Check = true
	return cfg
}

// wake has loop i run a pass, as the store's calls from the rig, outside any loop, start none,
// and settles.
func (sh *metaShards) wake(i int) {
	sh.loops[i].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer})
	sh.r.Settle()
}

// fillToNoSpace writes chunks from 100 up, 32 KiB at a time and then a block at a time, until the
// store refuses a write of each size for room.
func fillToNoSpace(t *testing.T, r *storetest.Rig) {
	c := 0
	for _, size := range []int{32 << 10, core.BlockSize} {
		data := storetest.Fill(size, 7)
		per := core.ChunkSize / size
		for n := 0; ; n++ {
			if n == 2*int(storetest.DiskBytes)/size {
				t.Fatalf("the disk never filled for %d-byte writes", size)
			}
			id := r.Write(storetest.Chunk(uint32(100+c+n/per)), uint32(n%per*size), data, 0)
			r.Settle()
			reply, _ := r.Reply(id)
			if errors.Is(reply.Err, disklog.ErrNoSpace) {
				c += n/per + 1
				break
			}
			if reply.Err != nil {
				t.Fatalf("write %d of %d bytes: %v", n, size, reply.Err)
			}
		}
	}
}

// A replica's round fails for room after a due checkpoint marked its tree and before the replica
// hears of the manifest. It starts again in place, and Raft applies its log again from the
// storage's base, which need not reach the mark yet, as the newest commit index was never written.
// The log keeps the entries from there: a compaction to the mark would have Raft find them gone and
// panic, and take every disk of the node down with it.
func TestAReplicaStartedAgainKeepsTheEntriesRaftAppliesAgain(t *testing.T) {
	sh := newMetaShards(t, roomConfig(), 1)
	sh.tick()
	sh.propose(1, 4, 600)
	var held []raftshard.Mail
	hold := true
	sh.r.Mail = func(m *raftshard.Mail) {
		if hold && m.Kind == raftshard.MailCheckpointed {
			held = append(held, *m)
			return
		}
		sh.mail(m)
	}
	sh.r.S.RemoteFull()
	sh.wake(1)
	rep, log := sh.reps[1], sh.r.S.Log()
	before := rep.a.Shard()
	if len(held) != 1 || log.CheckpointDue() {
		t.Fatalf("%d checkpoints held back, want one", len(held))
	}
	log.SetNoRoom(true)
	for n := 0; ; n++ {
		id := sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, byte(n)), 0)
		sh.r.Settle()
		if reply, _ := sh.r.Reply(id); errors.Is(reply.Err, disklog.ErrNoSpace) {
			break
		} else if reply.Err != nil || n == 1000 {
			t.Fatalf("write %d answered %v, want no space in the end", n, reply.Err)
		}
	}
	sh.propose(1, 1, 600)
	applied, _ := rep.a.Shard().Applied()
	if mark := before.State().Applied(); rep.a.Shard() == before || applied >= mark {
		t.Fatalf("the replica started again %v and applied to %d again, its checkpoint's mark at %d", rep.a.Shard() != before, applied, mark)
	}
	log.SetNoRoom(false)
	hold = false
	sh.mail(&held[0])
	sh.wake(1)
	sh.tick()
	sh.propose(1, 4, 600)
	if err := rep.a.Err(); err != nil {
		t.Fatalf("the replica stopped with %v", err)
	}
	if n := len(rep.answers); n != 9 || rep.answers[rep.next] != nil {
		t.Fatalf("%d of 9 Txns answered, the last with %v", n, rep.answers[rep.next])
	}
	for tok, key := range rep.keys {
		if _, ok := rep.a.Shard().State().Tree().Get(key); !ok && rep.answers[tok] == nil {
			t.Fatalf("Txn %d, answered applied, is gone", tok)
		}
	}
}
