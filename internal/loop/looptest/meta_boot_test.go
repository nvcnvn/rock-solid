package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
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
