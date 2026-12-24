package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

func purgeOf(ino uint64) *Key {
	return &Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino}
}

// settling is an owner whose sessions 1 and 2 have the file open, of end chunks, with a settle of it
// from byte 10 pending.
func settling(t *testing.T, p regPlants, end uint64) *owner {
	o := newOwner(t, p)
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	o.reg(RegOpen, 1)
	o.reg(RegOpen, 2)
	o.settles(end, 3)
	return o
}

// settles puts a settle of the file from byte 10 up to chunk end.
func (o *owner) settles(end, token uint64) {
	o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(regFile)), AppendPurge(nil, Purge{Start: 10, End: end, Settles: true}))}}, token)
	o.c.settle()
}

// drainedAt answers the owner's drain for session with mark.
func (o *owner) drainedAt(session, mark uint64) {
	o.mark = mark
	o.reg(RegDrained, session)
}

// run runs the purger until nothing of the file's entry is left, answering its punches, ps first,
// and returns them.
func (o *owner) run(ps ...PurgePunch) []PurgePunch {
	all := slices.Clone(ps)
	for range 400 {
		o.c.call(o.l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				o.sv.Punched(p.Token, true)
			}
			o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
		})
		all = append(all, ps...)
		o.c.settle()
		for _, pt := range slices.Clone(o.sv.pending) {
			if a, ok := o.c.n[o.l].answers[pt.token]; ok {
				o.sv.purgeAnswered(&a)
			}
		}
		if !o.has(purgeOf(regFile)) {
			return all
		}
	}
	o.t.Fatal("the entry is still pending")
	return nil
}

// lowest is the first byte of inode ino that ps zero.
func lowest(ps []PurgePunch, ino uint64) uint64 {
	low := uint64(1 << 63)
	for _, p := range ps {
		if p.Inode == ino {
			low = min(low, uint64(p.Index)*core.ChunkSize+uint64(p.Off))
		}
	}
	return low
}

// A settle zeroes the file from the highest mark a mount answers its drain with, the end of the
// writes it acknowledged, to the end of its allocation, whichever chunk the mark lies in. Run as a
// cut, it zeroes them (the purge model's neg-settle-ignores-marks).
func TestASettleSparesWhatLiveMountsWrote(t *testing.T) {
	for _, mark := range []uint64{5000, core.ChunkSize, 2*core.ChunkSize + 7} {
		for _, planted := range []bool{false, true} {
			o := settling(t, regPlants{}, 4)
			o.sv.pplant.ignoreMarks = planted
			o.purge()
			o.drainedAt(1, mark)
			o.drainedAt(2, 10)
			ps := o.run()
			if low := lowest(ps, regFile); (low < mark) != planted {
				t.Fatalf("planted %v: a settle zeroed from byte %d, a mount's acknowledged writes end at %d", planted, low, mark)
			} else if !planted && (low != mark || ps[len(ps)-1].Index != 3) {
				t.Fatalf("a settle zeroed from byte %d to chunk %d, want from %d to chunk 3", low, ps[len(ps)-1].Index, mark)
			}
		}
	}
}

// A settle whose highest mark lies past the allocation has nothing to zero, and its entry goes.
func TestASettlePastEveryChunkZeroesNothing(t *testing.T) {
	o := settling(t, regPlants{}, 1)
	o.purge()
	o.drainedAt(1, core.ChunkSize)
	o.drainedAt(2, 10)
	if ps := o.run(); len(ps) != 0 {
		t.Fatalf("the purger sent %+v", ps)
	}
}

// A long settle yields its turn to another file's entry and goes on: it still spares what the marks
// said, though the purger asks no mount again.
func TestALongSettleSparesTheMarksPastItsTurn(t *testing.T) {
	const other = regFile + 1
	o := settling(t, regPlants{}, 3*PurgeProgress)
	mark := uint64(PurgeProgress/2*core.ChunkSize + 9)
	o.purge()
	o.drainedAt(1, mark)
	o.drainedAt(2, 10)
	begun := o.purge()
	o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(other)), AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 4)
	o.c.settle()
	ps := o.run(begun...)
	first := slices.IndexFunc(ps, func(p PurgePunch) bool { return p.Inode == regFile })
	between := slices.IndexFunc(ps, func(p PurgePunch) bool { return p.Inode == other })
	if last := ps[len(ps)-1]; first > between || between < 0 || last.Inode != regFile {
		t.Fatalf("the other file's punch is %d of %d, the settle's first %d: it never ran inside the settle", between, len(ps), first)
	}
	if low := lowest(ps, regFile); low != mark {
		t.Fatalf("the settle zeroed from byte %d, a mount's acknowledged writes end at %d", low, mark)
	}
}

// A purger that takes over drains a settle again, as it knows no mark its predecessor heard.
func TestANewPurgerDrainsASettleAgain(t *testing.T) {
	o := settling(t, regPlants{}, 4)
	o.purge()
	o.drainedAt(1, 5000)
	o.drainedAt(2, 10)
	o.purge()
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	for s := uint64(1); s <= 2; s++ {
		o.reg(RegReopen, s)
		o.reg(RegReclaimed, s)
	}
	o.later(ReclaimGap)
	if ps := o.purge(); len(ps) != 0 {
		t.Fatalf("the new purger sent %+v before any mount answered it", ps)
	}
	o.drainedAt(1, 5000)
	o.drainedAt(2, 10)
	if low := lowest(o.run(), regFile); low != 5000 {
		t.Fatalf("the new purger zeroed from byte %d, a mount's acknowledged writes end at 5000", low)
	}
}

// A mount's answer to a drain of the owner before counts for none of the next one's, though each owner numbers its
// drains from 1, so the two have one number: the mount wrote to byte 5000 since it sent it.
func TestAnAnswerToAnEarlierOwnersDrainCountsForNoneOfTheNext(t *testing.T) {
	o := settling(t, regPlants{}, 4)
	o.purge()
	term, drain := o.c.n[o.l].s.raft.Term(), o.sv.reg.lastDrain
	o.failover(regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
	for s := uint64(1); s <= 2; s++ {
		o.reg(RegReopen, s)
		o.reg(RegReclaimed, s)
	}
	o.later(ReclaimGap)
	o.purge()
	if o.sv.reg.lastDrain != drain {
		t.Fatalf("the next owner's drain is number %d, the last one's %d", o.sv.reg.lastDrain, drain)
	}
	o.term = term
	o.drainedAt(1, 10)
	o.term = 0
	o.drainedAt(1, 5000)
	o.drainedAt(2, 10)
	if low := lowest(o.run(), regFile); low != 5000 {
		t.Fatalf("the next owner zeroed from byte %d, a mount's acknowledged writes end at 5000", low)
	}
}

// A new owner drains no file in its grace period: session 1, which has not re-registered its open,
// has acknowledged writes to byte 5000 it would not be asked about. The planted bug drains then
// (the purge model's neg-drain-in-grace).
func TestAnOwnerInItsGracePeriodRunsNoSettle(t *testing.T) {
	for _, p := range []regPlants{{}, {drainInGrace: true}} {
		o := settling(t, p, 4)
		o.failover(p)
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.later(ReclaimGap)
		if ps := o.purge(); len(ps) > 0 != p.drainInGrace {
			t.Fatalf("with %+v, an owner in its grace period sent %+v", p, ps)
		}
	}
}

// An ask to drain names what it is for, a truncate or a settle, and the file's ctime as the drain
// began, which says to the mount which of its writes came before.
func TestADrainAskNamesItsKindAndTheFilesCtime(t *testing.T) {
	for _, cuts := range []bool{false, true} {
		o := settling(t, regPlants{}, 4)
		a, b := regAttr, regAttr
		b.Ctime = 77
		if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
			t.Fatal(err)
		}
		o.c.txn(o.l, o.fs.Txn, 4)
		o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(regFile)), AppendPurge(nil, Purge{Start: 10, End: 4, Settles: !cuts}))}}, 5)
		o.c.settle()
		o.purge()
		for i := range o.sent {
			_, _, ask, err := DecodeDrain(o.c.n[o.l].pool, &o.sent[i].Msg)
			if err != nil || ask.Cuts != cuts || ask.Ctime != b.Ctime {
				t.Errorf("cuts %v: the owner asked %+v, %v, the file's ctime %d", cuts, ask, err, b.Ctime)
			}
		}
		if len(o.sent) != 2 {
			t.Errorf("cuts %v: the owner sent %d asks, want 2", cuts, len(o.sent))
		}
	}
}

// An owner asks a mount again until it counts its answer, so the mount may answer a drain twice, and
// the second answer come once a later drain waits: the mount wrote to byte 5000 since. The planted
// bug counts it (the purge model's neg-drain-any-answer).
func TestALateDrainAnswerCountsForNoLaterDrain(t *testing.T) {
	for _, p := range []regPlants{{}, {anyDrainAnswer: true}} {
		o := settling(t, p, 4)
		o.purge()
		first := o.sv.reg.lastDrain
		o.drainedAt(1, 10)
		o.drainedAt(2, 10)
		o.run()
		o.settles(4, 4)
		o.later(PurgeIdle)
		o.purge()
		if o.sv.reg.lastDrain == first {
			t.Fatal("no second drain began")
		}
		o.drain = first
		o.drainedAt(1, 10)
		o.drain = 0
		o.drainedAt(1, 5000)
		o.drainedAt(2, 10)
		if low := lowest(o.run(), regFile); (low < 5000) != p.anyDrainAnswer {
			t.Fatalf("with %+v, the second settle zeroed from byte %d, a mount's acknowledged writes end at 5000", p, low)
		}
	}
}

// A settle moves the file's ctime, so a node that reads the attributes sees them change, and is
// refused while a purge is pending or the attributes moved; a truncate merged into it cuts.
func TestASettleCommitsOnceAndATruncateOverItCuts(t *testing.T) {
	h := newFS(t)
	f, a := ino(1, 70), plain
	a.Size, a.AllocEnd = 5000, 4
	h.create(RootInode, "f", f, a)
	old := h.read(f)
	h.ok(h.f.Settle(f, old, 1))
	if p := h.purge(f); p == nil || *p != (Purge{Start: 5000, End: 4, Settles: true}) {
		t.Fatalf("a settle of 5000 bytes and 4 chunks put %+v", p)
	}
	if now := h.read(f); now.Ctime <= old.Ctime || now.Size != old.Size || now.AllocEnd != old.AllocEnd {
		t.Fatalf("a settle turned %+v into %+v", old, now)
	}
	h.fails(h.f.Settle(f, old, 2), false)
	h.fails(h.f.Settle(f, h.read(f), 2), false)
	cut := h.attr(f)
	cut.Size = 300
	h.ok(h.f.Truncate(f, h.read(f), &cut, h.purge(f)))
	if p := h.purge(f); *p != (Purge{Start: 300, End: 4}) {
		t.Fatalf("a truncate to 300 over the settle left %+v", p)
	}
}

// A long settle records progress, yields, and ends in one run behind another file's entry. Live
// mounts then commit the file up to that progress' start, and one writes on, acknowledged and not
// committed, when a second settle of the same range is put: its entry equals the progress the purger
// recorded for the first, but no mount answered it, so it is drained as any other.
func TestASettleEqualToAnOldProgressIsDrained(t *testing.T) {
	const other = regFile - 1
	const end = PurgeProgress + 2
	o := settling(t, regPlants{}, end)
	o.purge()
	o.drainedAt(1, 10)
	o.drainedAt(2, 10)
	begun := o.purge()
	o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(other)), AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 4)
	o.c.settle()
	ps := o.run(begun...)
	if len(ps) != end+1 {
		t.Fatalf("the two entries took %d punches", len(ps))
	}
	const size = PurgeProgress * core.ChunkSize
	o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(regFile)), AppendPurge(nil, Purge{Start: size, End: end, Settles: true}))}}, 5)
	o.c.settle()
	for range 5 {
		o.later(PurgeIdle)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the second settle zeroes from byte %d before any mount answered its mark: a mount's acknowledged writes from %d on are lost", lowest(ps, regFile), uint64(size))
		}
	}
}

// A long settle yields after a record of progress, and its entry is then replaced by another of the
// same file: that one is drained, whatever was recorded for the first.
func TestAnEntryThatReplacesADrainedOneIsDrained(t *testing.T) {
	o := settling(t, regPlants{}, PurgeProgress+2)
	o.purge()
	o.drainedAt(1, 10)
	o.drainedAt(2, 10)
	ps := o.purge()
	for range 400 {
		o.c.call(o.l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				o.sv.Punched(p.Token, true)
			}
			o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
		})
		o.c.settle()
		if len(o.sv.pending) > 0 {
			break
		}
	}
	a, ok := o.c.n[o.l].answers[o.sv.pending[0].token]
	if !ok || !o.sv.pending[0].progress {
		t.Fatal("no progress was recorded")
	}
	o.sv.purgeAnswered(&a)
	o.settles(PurgeProgress+3, 9)
	for range 5 {
		o.later(PurgeIdle)
		if ps := o.purge(); len(ps) != 0 {
			t.Fatalf("the new entry sent %d punches before any mount answered", len(ps))
		}
	}
}

// A mount that closed the file since its drain began is waited for no more, also once it opened it again, and one that
// has had it open all along is; planted forgetsWaiter, the purge runs without the second one's answer.
func TestADrainForgetsOnlyTheMountsThatClosedTheFile(t *testing.T) {
	for _, forgets := range []bool{false, true} {
		o := newOwner(t, regPlants{forgetsWaiter: forgets})
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegOpen, 1)
		o.reg(RegOpen, 2)
		o.cut(3, 9)
		sent := len(o.purge())
		for _, reg := range []byte{RegRelease, RegOpen} {
			o.reg(reg, 1)
			o.later(PurgeIdle)
			sent += len(o.purge())
		}
		if sent != 0 != forgets {
			t.Fatalf("forgetsWaiter %v: the purger sent %d punches before session 2 answered", forgets, sent)
		}
		if forgets {
			continue
		}
		o.reg(RegDrained, 2)
		if ps := o.run(); len(ps) != 1 {
			t.Fatalf("once session 2 answered, the purger sent %+v, want one punch, with no answer of session 1", ps)
		}
	}
}
