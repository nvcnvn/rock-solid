package looptest

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
)

// bootRig runs a store whose chunk index has a run in a durable manifest, then adds a new
// replica on loop 0 that a due checkpoint names before it starts, so no run holds its base.
type bootRig struct {
	*metaShards
	chunk, seg uint32
}

func newBootRig(t *testing.T) *bootRig {
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 1 << 20
	b := &bootRig{metaShards: newMetaShards(t, cfg)}
	b.write()
	b.r.S.RemoteFull()
	b.write()
	b.r.Settle()
	b.on = []int{0}
	b.opened(b.r.S, false)
	return b
}

func (b *bootRig) write() {
	b.r.Write(storetest.Chunk(b.chunk), 0, storetest.Fill(core.BlockSize, byte(b.chunk)), 0)
	b.chunk++
}

// step has the chunk index install a merge step, so the next manifest is a step checkpoint
// naming the replica with the replay LSN it reported, and names that manifest in a header.
func (b *bootRig) step() {
	tree := b.r.S.Index().Tree()
	if costs := tree.RunCosts(nil); len(costs) > 0 {
		b.seg = costs[0].Pieces[0].Segment
	}
	if tree.MarkRewrite(b.seg) == 0 {
		b.t.Fatal("no run of the chunk index to rewrite")
	}
	b.write()
	b.r.Settle()
	b.r.S.Log().NameNewest()
	b.write()
}

// due has a due checkpoint flush the replica's tree, which compacts its log to its mark.
func (b *bootRig) due() {
	b.r.S.RemoteFull()
	b.write()
	b.r.Settle()
}

func (b *bootRig) restart(stage string) {
	b.r.Restart()
	if a := b.reps[0].a; a.Shard() == nil {
		b.t.Fatalf("%s: the replica did not restore: %v", stage, a.Err())
	}
	b.tick()
	b.check(0)
	b.propose(0, 2, 100)
	b.check(0)
}

// TestANewMetaShardRestoresAfterACrashAtEachPointBeforeItsFirstFullCheckpoint crashes a new
// replica, on a base only its boot round holds, at each point from its first hard state to its
// first due checkpoint: every restart restores it with every Txn it answered.
func TestANewMetaShardRestoresAfterACrashAtEachPointBeforeItsFirstFullCheckpoint(t *testing.T) {
	for name, run := range map[string]func(b *bootRig){
		"first hard state": func(b *bootRig) {},
		"txns":             func(b *bootRig) { b.propose(0, 4, 100) },
		"step checkpoint":  func(b *bootRig) { b.propose(0, 4, 100); b.step() },
		"step then due": func(b *bootRig) {
			b.propose(0, 4, 100)
			b.step()
			b.propose(0, 2, 100)
			b.due()
		},
		"due then step": func(b *bootRig) {
			b.propose(0, 4, 100)
			b.due()
			b.propose(0, 2, 100)
			b.step()
		},
		"step, restart, step": func(b *bootRig) {
			b.propose(0, 4, 100)
			b.step()
			b.restart("first restart")
			b.propose(0, 2, 100)
			b.step()
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBootRig(t)
			b.tick()
			run(b)
			b.restart(name)
		})
	}
}

// TestANewMetaShardWhoseBootRoundACrashLostRestoresOnItsBaseAfterAStepCheckpoint has a new
// replica's loop short of buffers for its boot round while the due checkpoint it asked for, and a
// step checkpoint named in a segment header, name it unstarted; the process crashes before the
// boot round is written. The restart, mailing the replica nothing, writes its boot state again
// (RoundShard.recovered) and the replica starts with no due checkpoint asked, commits Txns, and a
// step checkpoint names it with the replay LSN it reported. A restart restores it on its base.
func TestANewMetaShardWhoseBootRoundACrashLostRestoresOnItsBaseAfterAStepCheckpoint(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 1 << 20
	b := &bootRig{metaShards: newMetaShards(t, cfg)}
	pool := b.loops[0].Context().Pool
	for {
		if _, err := pool.Alloc(core.BlockSize); err != nil {
			break
		}
	}
	b.write()
	b.on = []int{0}
	b.opened(b.r.S, false)
	b.write()
	b.r.Settle()
	if b.reps[0].a.Shard() != nil {
		t.Fatal("the replica started with no buffer for its boot round")
	}
	b.r.S.RemoteFull()
	b.write()
	b.r.Settle()
	b.step()
	b.r.Settle()
	b.sd.Restart()
	b.r.Reopen()
	if len(b.r.S.Index().Tree().RunCosts(nil)) == 0 {
		t.Fatal("the restart loaded no run of the chunk index")
	}
	b.tick()
	b.propose(0, 4, 100)
	b.step()
	b.restart("after the step checkpoint")
}

// TestANewMetaShardCompactedAtItsBaseRestores has due checkpoints flush a new replica's tree while
// it is still at its base (mark == base), which now compacts at the base and frees its boot
// rounds, then crashes at each point after: every restart restores it with every Txn it answered.
func TestANewMetaShardCompactedAtItsBaseRestores(t *testing.T) {
	for name, run := range map[string]func(b *bootRig){
		"due":             func(b *bootRig) { b.due() },
		"due, due":        func(b *bootRig) { b.due(); b.due() },
		"due, step":       func(b *bootRig) { b.due(); b.step() },
		"due, due, step":  func(b *bootRig) { b.due(); b.due(); b.step() },
		"due, step, due":  func(b *bootRig) { b.due(); b.step(); b.due() },
		"due, tick, step": func(b *bootRig) { b.due(); b.tick(); b.propose(0, 4, 100); b.step() },
		"due, tick, due":  func(b *bootRig) { b.due(); b.tick(); b.propose(0, 4, 100); b.due() },
		"due, due, tick":  func(b *bootRig) { b.due(); b.due(); b.tick(); b.propose(0, 4, 100) },
		"due, tick, due, due": func(b *bootRig) {
			b.due()
			b.tick()
			b.propose(0, 4, 100)
			b.due()
			b.due()
		},
		"due, step, step, due, step": func(b *bootRig) {
			b.due()
			b.step()
			b.step()
			b.due()
			b.tick()
			b.propose(0, 4, 100)
			b.step()
		},
		"due, restart, due, step": func(b *bootRig) {
			b.due()
			b.restart("first restart")
			b.due()
			b.propose(0, 2, 100)
			b.step()
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBootRig(t)
			run(b)
			b.restart(name)
		})
	}
}

// TestANewMetaShardThatOnlyFollowsMovesItsFloorPastItsBootRounds has a new replica on its boot
// state take heartbeats of ever higher terms from a leader whose entries never reach it, so it
// writes hard states but applies nothing past its base, through due checkpoints: the replay LSN
// it reports moves past its boot and name rounds, which the checkpoints' runs now hold.
func TestANewMetaShardThatOnlyFollowsMovesItsFloorPastItsBootRounds(t *testing.T) {
	b := newBootRig(t)
	rep := b.reps[0]
	b.loops[0].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
	b.r.Settle()
	if rep.a.Shard() == nil {
		t.Fatalf("the replica did not start: %v", rep.a.Err())
	}
	first := uint64(0)
	var replay []uint64
	for k := range 6 {
		hb := raftpb.Message{Type: raftpb.MsgHeartbeat, From: 2, To: 1, Term: uint64(10 + k)}
		b.loops[0].Inbox().Post(&core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: b.node, Loop: 1}, Msg: raftFrom(t, hb, rep.group)})
		b.r.Settle()
		b.due()
		for _, r := range b.replies {
			if r.Kind == loop.ReplyReplay && r.Owner == metaOwner(0) {
				if first == 0 {
					first = r.LSN
				}
				replay = append(replay, r.LSN)
			}
		}
		b.replies = b.replies[:0]
	}
	if applied, _ := rep.a.Shard().Applied(); applied != 1 {
		t.Fatalf("the replica applied to %d", applied)
	}
	if len(replay) < 4 {
		t.Fatalf("through 6 due checkpoints the replica's replay LSN moved only from %d to %v: its boot rounds pin the floor", first, replay)
	}
	b.restart("after the due checkpoints")
}

// A new voter whose group never gets a leader, its other members away, wrote only its boot rounds, which
// a checkpoint made dead, and holds no blob in the log. Chunk writes go on over one block, a few times the disk
// over, with checkpoints between them. The replica needs no record replayed, so the replay floor follows the
// checkpoints, and the disk takes every write.
func TestAReplicaWithoutBlobsHoldsNoReplayFloor(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 256 << 10
	sh := (&metaShards{t: t, cfg: cfg, on: []int{1}, trio: true}).format()
	sh.r.Settle()
	log := sh.r.S.Log()
	for n := range 40_000 {
		id := sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, byte(n)), 0)
		sh.r.Settle()
		if reply, _ := sh.r.Reply(id); reply.Err != nil {
			t.Fatalf("write %d of one block answered %v: floor at %d, the newest manifest at %d, %d segments free; %s has the lowest replay point",
				n, reply.Err, log.ReplayFloor(), log.Manifest().LSN, log.FreeSegments(), sh.r.S.FillView().FloorIndex)
		}
	}
	t.Logf("floor at %d, the newest manifest at %d, %d segments free", log.ReplayFloor(), log.Manifest().LSN, log.FreeSegments())
}
