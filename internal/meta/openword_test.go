package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A mount's word that its drain goes on keeps its session past recall_timeout, for as long as it
// comes; it is no answer, so the purge waits, and it speaks for no other mount: one silent beside
// it is asked evicted after recall_timeout, and so is one whose word stops. Taken for an answer
// (neg-word-answers) the word starts the purge over writes in flight; taken for every mount
// (neg-word-for-all) it keeps a silent one, and the wait, for ever.
func TestAWordThatADrainGoesOnKeepsItsMountAndNoOther(t *testing.T) {
	for _, p := range []regPlants{{}, {wordAnswers: true}, {wordForAll: true}} {
		o := newOwner(t, p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegOpen, 1)
		o.reg(RegOpen, 2)
		a, b := regAttr, regAttr
		b.Size, b.AllocEnd = 3, 0
		if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, 3)
		o.c.settle()
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the purger sent %v before any drain answered", ps)
		}
		const words = 12
		var evicted []uint64
		run := func(speak bool) {
			for range words {
				o.later(RecallTimeout / words)
				evicted = append(evicted, o.sv.Evictions(nil)...)
				if speak {
					o.reg(RegDraining, 1)
				}
			}
		}
		run(true)
		if p.wordAnswers {
			if o.reg(RegDrained, 2); len(o.purge()) == 0 {
				t.Fatal("planted: the purge waits though mount 1's word was taken for its answer")
			}
			continue
		}
		if want := []uint64{2}; slices.Equal(evicted, want) == p.wordForAll {
			t.Fatalf("with %+v, sessions %v were asked evicted after recall_timeout, want 2 alone but with the plant", p, evicted)
		}
		if p.wordForAll {
			continue
		}
		wait := func() DrainWait {
			var w DrainWait
			o.c.call(o.l, func(ctx *core.Context, _ *Output) { w, _ = o.sv.LongestDrain(ctx, o.c.n[o.l].s) })
			return w
		}
		if w := wait(); w.Session != 2 || w.Node != 4 || w.Inode != regFile || w.Flushing || w.For < RecallTimeout-ReclaimGap {
			t.Fatalf("the facts name the drain's wait as %+v, want silent session 2 on node 4", w)
		}
		o.reg(RegDrained, 2)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the purger sent %v with mount 1's writes in flight", ps)
		}
		if w := wait(); w.Session != 1 || !w.Flushing || w.Pool != 1 {
			t.Fatalf("the facts name the drain's wait as %+v, want session 1, flushing to pool 1", w)
		}
		evicted = nil
		if run(true); len(evicted) != 0 {
			t.Fatalf("sessions %v were asked evicted while mount 1 said its drain goes on", evicted)
		}
		if run(false); !slices.Equal(evicted, []uint64{1}) {
			t.Fatalf("sessions %v were asked evicted for recall_timeout without a word, want 1", evicted)
		}
		if o.reg(RegDrained, 1); len(o.purge()) != 1 {
			t.Fatal("the purger sent no punch once both mounts drained")
		}
	}
}

// cut commits a truncate of the file to size, the Txn sent under id.
func (o *owner) cut(size uint64, id uint64) {
	o.t.Helper()
	a := regAttr
	var r ScanResult
	k := o.attrKey(regFile)
	if err := o.c.n[o.l].s.Scan(k, append(append([]byte(nil), k...), 0), 1, &r); err != nil || len(r.KVs) != 1 || DecodeAttr(r.KVs[0].Value, &a) != nil {
		o.t.Fatal("no attributes", err)
	}
	b := a
	b.Size, b.AllocEnd = size, 0
	pend := o.pendingPurge()
	if err := o.fs.Truncate(regFile, &a, &b, pend); err != nil {
		o.t.Fatal(err)
	}
	o.c.txn(o.l, o.fs.Txn, id)
	o.c.settle()
	if ans := o.c.answer(o.l, id); ans.Err != nil || ans.Result.FailedCheck >= 0 {
		o.t.Fatalf("the truncate to %d was answered %+v", size, ans)
	}
}

// pendingPurge is the file's purge entry, nil for none.
func (o *owner) pendingPurge() *Purge {
	k := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile})
	var r ScanResult
	if err := o.c.n[o.l].s.Scan(k, append(append([]byte(nil), k...), 0), 1, &r); err != nil {
		o.t.Fatal(err)
	}
	if len(r.KVs) == 0 {
		return nil
	}
	p, err := DecodePurge(r.KVs[0].Value)
	if err != nil {
		o.t.Fatal(err)
	}
	return &p
}

// A second truncate during a drain starts one of its own, which waits for the mount anew: a word for
// the first drain, or after the mount answered, counts for nothing, and one for the second is no
// answer.
func TestAWordCountsForItsOwnDrainAlone(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 1)
	o.cut(4000, 3)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v before the drain", ps)
	}
	o.drain = o.sv.reg.lastDrain
	o.reg(RegDraining, 1)
	o.cut(3, 4)
	o.later(PurgeIdle)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v after a word and a second cut", ps)
	}
	wait := func() (w DrainWait, ok bool) {
		o.c.call(o.l, func(ctx *core.Context, _ *Output) { w, ok = o.sv.LongestDrain(ctx, o.c.n[o.l].s) })
		return w, ok
	}
	o.later(ReclaimGap)
	o.reg(RegDraining, 1)
	if w, ok := wait(); !ok || w.Flushing {
		t.Fatalf("after a word for the first cut's drain, the second's wait is %+v", w)
	}
	o.drain = 0
	o.reg(RegDraining, 1)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v after a word for the second cut", ps)
	}
	if w, ok := wait(); !ok || !w.Flushing {
		t.Fatalf("the second cut's wait is %+v", w)
	}
	o.reg(RegDrained, 1)
	if ps := o.purge(); len(ps) == 0 {
		t.Fatal("the purge waits though the mount drained")
	}
	o.reg(RegDraining, 1)
	if w, ok := wait(); ok {
		t.Fatalf("a late word started a wait: %+v", w)
	}
}

// The facts say of a mount the owner's table shows fenced that it is, until the fence is acknowledged and its wait
// ends: no newer table will list it.
func TestTheFactsNameAFencedMountsDrain(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 2)
	o.cut(3, 3)
	o.purge()
	o.later(ReclaimGap)
	for _, fenced := range []bool{false, true} {
		if fenced {
			o.table(chunkstore.SessionTable{Version: 2, Acked: 1, Next: 3, Live: []uint64{1}, Nodes: []uint32{3}})
			o.later(ReclaimGap)
		}
		var w DrainWait
		var ok bool
		o.c.call(o.l, func(ctx *core.Context, _ *Output) { w, ok = o.sv.LongestDrain(ctx, o.c.n[o.l].s) })
		if !ok || w.Session != 2 || w.Fenced != fenced {
			t.Fatalf("the facts name the drain's wait as %+v, want session 2, fenced: %v", w, fenced)
		}
	}
}

// A mount whose session no table the owner holds lists yet is not asked to drain, so its silence
// tells nothing: it is evicted only recall_timeout after a newer table had the owner ask it.
func TestAMountIsEvictedOnlyForSilenceSinceItsFirstAsk(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 2)
	o.cut(3, 3)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the purger sent %v", ps)
	}
	asked := 0
	run := func(d core.Tick) (evicted []uint64) {
		for range 10 {
			o.later(d / 10)
			asked += len(o.drains())
			evicted = append(evicted, o.sv.Evictions(nil)...)
		}
		return evicted
	}
	if got := run(2 * RecallTimeout); asked != 0 || len(got) != 0 {
		t.Fatalf("asked %d times, sessions %v were asked evicted, want neither for a mount no table lists", asked, got)
	}
	o.table(chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	if got := run(RecallTimeout / 2); asked == 0 || len(got) != 0 {
		t.Fatalf("half of recall_timeout after the first of %d asks sessions %v were asked evicted", asked, got)
	}
	if got := run(RecallTimeout); !slices.Equal(got, []uint64{2}) {
		t.Fatalf("past recall_timeout of asks unanswered, sessions %v were asked evicted, want 2", got)
	}
}

// A table of the same version read before a session's start may replace the one that listed it. The owner can then ask
// the mount no more, so its silence tells nothing until a table lists it again.
func TestAMountIsNotEvictedWhileTheTableNoLongerListsIt(t *testing.T) {
	o := newOwner(t, regPlants{})
	newer := chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}}
	o.table(newer)
	o.reg(RegOpen, 2)
	o.cut(3, 3)
	o.purge()
	run := func(d core.Tick) (asked int, evicted []uint64) {
		for range 10 {
			o.later(d / 10)
			asked += len(o.drains())
			evicted = append(evicted, o.sv.Evictions(nil)...)
		}
		return asked, evicted
	}
	if asked, _ := run(ReclaimGap * 10); asked == 0 {
		t.Fatal("the listed mount was not asked")
	}
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	if asked, evicted := run(2 * RecallTimeout); asked != 0 || len(evicted) != 0 {
		t.Fatalf("asked %d times, sessions %v were asked evicted while no table listed the mount, want neither", asked, evicted)
	}
	if o.sv.FetchSessions() == 0 {
		t.Fatal("no newer table is asked for")
	}
	o.table(newer)
	if asked, evicted := run(2 * RecallTimeout); asked == 0 || len(evicted) == 0 {
		t.Fatalf("listed again and silent, the mount was asked %d times and sessions %v asked evicted", asked, evicted)
	}
}
