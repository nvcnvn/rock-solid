package looptest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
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
	startedAgainBeforeAManifest(t, nil)
}

// A replica that keeps that mark has its log drop entries Raft has yet to apply again, and Raft panics.
func TestAReplicaStartedAgainThatKeepsItsMarkPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic with the bug planted")
		}
	}()
	startedAgainBeforeAManifest(t, (*meta.RoundShard).PlantMarkKept)
}

func startedAgainBeforeAManifest(t *testing.T, plant func(*meta.RoundShard)) {
	sh := newMetaShards(t, roomConfig(), 1)
	if plant != nil {
		plant(sh.reps[1].a)
	}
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
	sh.propose(1, 1, 600)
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
	sh.r.Punch(storetest.Chunk(100), 0, core.ChunkSize, 0)
	sh.wake(1)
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
	if n := len(rep.answers); n != 10 || rep.answers[rep.next] != nil {
		t.Fatalf("%d of 10 Txns answered, the last with %v", n, rep.answers[rep.next])
	}
	for tok, key := range rep.keys {
		if _, ok := rep.a.Shard().State().Tree().Get(key); !ok && rep.answers[tok] == nil {
			t.Fatalf("Txn %d, answered applied, is gone", tok)
		}
	}
}

// smallSegments is roomConfig with segments of four blocks, so that a checkpoint soon needs one.
func smallSegments() chunkstore.Config {
	cfg := roomConfig()
	cfg.Log = disklog.DefaultConfig().ScaledTo(fullDiskBytes)
	cfg.Log.Check = true
	return cfg
}

// failCheckpoint has a due checkpoint fail for room, step giving the replica on loop 1 entries, at
// one that writes a memtable and a merge. It returns the next one's ask for a flush, held back as
// all after it are, with room on the disk again: that one leaves out the merge's inputs, so a step
// checkpoint follows it at once, naming the same runs with what the log then keeps. The replica's own
// asks for a step checkpoint are held back until then, as one still on its way is, so that a due one
// finds the merge's step.
func (sh *metaShards) failCheckpoint(step func()) *raftshard.Mail {
	log, failed := sh.r.S.Log(), false
	var held *raftshard.Mail
	heard := sh.heard
	sh.heard = func(r loop.Reply) bool { return r.Kind == loop.ReplyStep || heard != nil && heard(r) }
	defer func() { sh.heard = heard }()
	sh.r.Mail = func(m *raftshard.Mail) {
		switch s := sh.reps[1].a.Shard(); {
		case m.Kind == raftshard.MailFlush && (failed || s != nil && s.State().Tree().StepUnnamed()):
			if held == nil {
				next := *m
				held = &next
			}
			return
		case m.Kind == raftshard.MailFlushFailed:
			failed = true
			log.SetNoRoom(false)
		case m.Kind == raftshard.MailCheckpointed:
			log.SetNoRoom(false)
		}
		sh.mail(m)
	}
	for n := 0; !failed || held == nil; n++ {
		if n == 100 {
			sh.t.Fatalf("a checkpoint failed %v, the next one's flush held back %v", failed, held != nil)
		}
		m := held
		if m == nil {
			sh.r.S.RemoteFull()
		}
		if failed {
			sh.write()
		} else {
			step()
		}
		if m != nil {
			held = nil
			log.SetNoRoom(true)
			sh.mail(m)
			sh.wake(1)
		}
	}
	return held
}

// finishCheckpoint mails the replica the ask failCheckpoint held back, and writes chunks until a
// segment header names a manifest since, which a restart loads.
func (sh *metaShards) finishCheckpoint(held *raftshard.Mail) {
	sh.mail(held)
	sh.wake(1)
	for range 16 {
		sh.write()
	}
}

func (sh *metaShards) write() {
	sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 7), 0)
	sh.r.Settle()
}

// metaFollower is the replica on loop 1 of sh as a voter of a group of three, whose leader, voter 2,
// the test plays; last is the newest entry it sent.
type metaFollower struct {
	*metaShards
	last uint64
}

func newMetaFollower(t *testing.T) *metaFollower {
	f := &metaFollower{(&metaShards{t: t, cfg: smallSegments(), on: []int{1}, trio: true}).format(), 1}
	f.r.Settle()
	return f
}

func (f *metaFollower) post(m raftpb.Message) {
	m.To = 1
	b, err := m.Marshal()
	if err != nil {
		f.t.Fatal(err)
	}
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: f.node, Loop: uint32(m.From)}}
	head := binary.LittleEndian.AppendUint64([]byte{core.ProtoGroup}, f.reps[1].group)
	if err := ev.Msg.SetInline(append(append(head, 0), b...)); err != nil {
		f.t.Fatal(err)
	}
	f.loops[1].Inbox().Post(&ev)
}

func (f *metaFollower) send(m raftpb.Message) {
	f.post(m)
	f.r.Settle()
}

// commit sends the follower two entries, and then their commit.
func (f *metaFollower) commit() {
	logTerm := min(f.last, 2)
	f.send(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: logTerm, Index: f.last, Commit: f.last, Entries: []raftpb.Entry{{Term: 2, Index: f.last + 1}, {Term: 2, Index: f.last + 2}}})
	f.last += 2
	f.send(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: 2, Index: f.last, Commit: f.last})
}

// A voter's round fails for room and it starts again in place, its state holding entries Raft has
// yet to apply again. It is elected, and a peer needs a snapshot, as its log compacted, before the
// new leader commits anything. The leader sends one once Raft has caught up with the state.
func TestAReplicaStartedAgainSendsASnapshotAsLeader(t *testing.T) {
	f := newMetaFollower(t)
	a := f.reps[1].a
	for n := 0; a.Storage().Base().Index < 8; n++ {
		if n == 100 {
			t.Fatal("the replica never compacted")
		}
		f.commit()
		f.r.S.RemoteFull()
		f.write()
	}
	f.commit()
	before := a.Shard()
	f.r.S.Log().SetNoRoom(true)
	for n := 0; a.Shard() == before; n++ {
		if n == 200 {
			t.Fatalf("the replica did not start again: %v", a.Err())
		}
		f.r.Write(storetest.Chunk(100), 0, storetest.Fill(32<<10, 3), 0)
		f.commit()
		f.wake(1)
	}
	f.r.S.Log().SetNoRoom(false)
	applied, _ := a.Shard().Raft().Applied()
	if state := a.Shard().State().Applied(); state <= applied {
		t.Fatalf("Raft applied %d again, not short of the state's %d", applied, state)
	}
	f.sent, f.ticking = nil, true
	f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
	seen, acked := 0, uint64(0)
	for n := 0; n < 2_000_000 && f.s.Step(); n++ {
		for ; seen < len(f.sent); seen++ {
			switch m := f.sent[seen]; {
			case m.Type == raftpb.MsgPreVote:
				f.post(raftpb.Message{Type: raftpb.MsgPreVoteResp, From: m.To, Term: m.Term})
			case m.Type == raftpb.MsgVote:
				f.post(raftpb.Message{Type: raftpb.MsgVoteResp, From: m.To, Term: m.Term})
			case m.Type == raftpb.MsgApp && m.To == 3:
				f.post(raftpb.Message{Type: raftpb.MsgAppResp, From: 3, Term: m.Term, Index: m.Index, Reject: true})
			case m.Type == raftpb.MsgApp:
				acked = max(acked, m.Index+uint64(len(m.Entries)))
				f.post(raftpb.Message{Type: raftpb.MsgAppResp, From: 2, Term: m.Term, Index: acked})
			case m.Type == raftpb.MsgHeartbeat:
				f.post(raftpb.Message{Type: raftpb.MsgHeartbeatResp, From: m.To, Term: m.Term})
			case m.Type == raftpb.MsgSnap:
				if m.Snapshot == nil || len(m.Snapshot.Data) == 0 {
					t.Fatalf("the snapshot sent carries no state: %+v", m.Snapshot)
				}
				return
			}
		}
	}
	t.Fatalf("the replica, leader %d of term %d, sent no snapshot: %v", a.Shard().Raft().Leader(), a.Shard().Raft().Term(), a.Err())
}

// restartAfterAFailedCheckpoint has a due checkpoint fail for room, and the replica apply more Txns
// before the next one asks it to flush, which writes only the memtable the failed one froze. It
// restarts the disk after that one; plant, if set, plants a bug in the replica first.
func restartAfterAFailedCheckpoint(t *testing.T, plant func(*meta.RoundShard)) *metaShards {
	sh := newMetaShards(t, smallSegments(), 1)
	if plant != nil {
		plant(sh.reps[1].a)
	}
	sh.tick()
	held := sh.failCheckpoint(func() { sh.propose(1, 2, 60) })
	sh.propose(1, 2, 60)
	sh.finishCheckpoint(held)
	sh.r.Restart()
	return sh
}

// The checkpoint after a failed one leaves in the log the entries applied since: every Txn answered
// is there after a restart.
func TestACheckpointAfterAFailedOneKeepsTheEntriesItDoesNotWrite(t *testing.T) {
	sh := restartAfterAFailedCheckpoint(t, nil)
	sh.tick()
	sh.check(1)
}

// A replica whose log compacts to its newest applied index whatever the checkpoint wrote loses the
// entries in between, and stops at the restart.
func TestALogCompactedPastWhatACheckpointWroteStopsTheReplica(t *testing.T) {
	sh := restartAfterAFailedCheckpoint(t, (*meta.RoundShard).PlantMarkNewest)
	sh.r.Settle()
	if err := sh.reps[1].a.Err(); !errors.Is(err, raftshard.ErrBadRound) {
		t.Fatalf("with the bug planted the restarted replica's error is %v, want %v", err, raftshard.ErrBadRound)
	}
}

// The same at a follower of a group of three, whose acknowledgement committed the entries applied
// since the failed checkpoint while the third voter lagged behind. Restarted, it runs and
// refuses its vote to that voter, whose log ends before them: the two are a majority, and would
// lead the group without entries it committed.
func TestAVoterRestartedAfterAFailedCheckpointRefusesALogWithoutWhatItAcknowledged(t *testing.T) {
	f := newMetaFollower(t)
	held := f.failCheckpoint(f.commit)
	lagging := f.last
	f.commit()
	f.commit()
	if applied, _ := f.reps[1].a.Shard().Applied(); f.acked != f.last || applied != f.last {
		t.Fatalf("the follower acknowledged %d and applied %d of %d entries", f.acked, applied, f.last)
	}
	f.finishCheckpoint(held)
	f.r.Restart()
	f.r.Settle()
	// Its node grants no lease and it votes for no one until it waited out what it granted before.
	f.sent, f.ticking = nil, true
	f.loops[1].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
	i := -1
	for n := 0; i < 0 && n < 1_000_000 && f.s.Step(); n++ {
		if n%1000 == 0 {
			f.post(raftpb.Message{Type: raftpb.MsgVote, From: 3, Term: 3, LogTerm: 2, Index: lagging})
			i = slices.IndexFunc(f.sent, func(m raftpb.Message) bool { return m.Type == raftpb.MsgVoteResp && m.To == 3 })
		}
	}
	if i < 0 || !f.sent[i].Reject {
		t.Fatalf("the voter, which had acknowledged entry %d, answered a candidate whose log ends at %d with %+v", f.last, lagging, f.sent)
	}
}
