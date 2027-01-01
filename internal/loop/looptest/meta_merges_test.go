package looptest

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// TestMergesOfAMetaShardFlushNoMemtable has a MetaStore replica take ten replay windows of Txns
// without a pause, its tree merging beside them: the disk takes a few times their bytes, as it does
// only while a merge step is named without a flush of the memtable, whose small run the next merge
// would take again. A restart then restores every Txn answered.
func TestMergesOfAMetaShardFlushNoMemtable(t *testing.T) {
	const replay, windows, most = 2 << 20, 10, 8
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = replay
	sh := (&metaShards{t: t, cfg: cfg, on: []int{0}, tree: &lsm.Config{MaxPiece: 56 << 10, StepBytes: replay, Check: true}}).format()
	sh.tick()
	rep, before := sh.reps[0], sh.r.S.Log().Writes()
	wrote := func() (data, disk uint64) {
		w := sh.r.S.Log().Writes()
		return (w.Data - before.Data) * core.BlockSize, (w.Disk - before.Disk) * core.BlockSize
	}
	for data := uint64(0); data < windows*replay; data, _ = wrote() {
		for range 4 {
			rep.next++
			rep.keys[rep.next] = fmt.Appendf(nil, "\x01k%06d", rep.next*7919%1000003)
			rep.pending = append(rep.pending, rep.next)
		}
		sh.loops[0].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer, IO: core.IOID(600)})
		for range 40 {
			sh.s.Step()
		}
		if !sh.r.S.Serving() || rep.a.Err() != nil {
			t.Fatalf("stopped: the store on %v, the replica on %v", sh.r.S.Err(), rep.a.Err())
		}
	}
	if data, disk := wrote(); disk > most*data {
		t.Errorf("the disk took %d bytes for %d of Txns, over %d times", disk, data, most)
	}
	sh.r.Settle()
	sh.r.Restart()
	sh.tick()
	sh.check(0)
}

// TestAMergeOfManyStepsEndsWithoutAFullCheckpoint has a MetaStore replica's tree start a merge of
// many steps as its store goes idle: each step's checkpoint starts the next, to the last, and no
// full checkpoint comes.
func TestAMergeOfManyStepsEndsWithoutAFullCheckpoint(t *testing.T) {
	sh := newMetaShards(t, storetest.Config(), 0)
	sh.tick()
	tree := sh.reps[0].a.Shard().State().Tree()
	full, steps := 0, 0
	sh.r.Mail = func(m *raftshard.Mail) {
		switch m.Kind {
		case raftshard.MailFlush:
			full++
		case raftshard.MailStepFlush:
			steps++
		}
		sh.mail(m)
	}
	asked := 0
	for steps == 0 {
		if asked++; asked > 20 {
			t.Fatal("no merge began in 20 checkpoints")
		}
		sh.propose(0, 24, 600)
		sh.r.S.RemoteFull()
		sh.propose(0, 1, 600)
	}
	if steps < 3 || full != asked || tree.StepUnnamed() || tree.Runs() > 2 {
		t.Fatalf("%d step checkpoints and %d full of %d asked for left %d runs, a step unnamed %v", steps, full, asked, tree.Runs(), tree.StepUnnamed())
	}
	sh.r.Restart()
	sh.tick()
	sh.check(0)
}
