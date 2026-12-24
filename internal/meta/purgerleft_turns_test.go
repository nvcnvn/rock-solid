package meta

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// host runs the purger as a device does, up to turns turns at one time, then has what it proposed commit and answered.
func (r *leftRig) host(turns int) {
	r.call(r.l, func(ctx *core.Context, out *Output) {
		for range turns {
			for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
				if r.stuck(p) {
					r.sv.PunchLeft(p.Token, LeftUnfound)
				} else {
					r.sv.Punched(p.Token, true)
				}
			}
		}
	})
	r.settle()
	for _, pt := range slices.Clone(r.sv.pending) {
		if a, ok := r.n[r.l].answers[pt.token]; ok {
			r.sv.purgeAnswered(&a)
		}
	}
	r.renewLeases()
}

// The purger remembers purgeLeft entries it left; a stuck one past that is tried on every pass. One such ahead of a
// long entry of its slot starts every run there, which stops before the long one, so that is never purged though its
// chunks all serve.
func TestALongEntryBehindAStuckOneNotRememberedIsPurged(t *testing.T) {
	for _, stuck := range []uint64{10, purgeLeft + 10} {
		const slot = 2 * leftSlot
		r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode != slot|2 && p.Inode != slot|3 }, nil)
		for i := uint64(0); i < stuck; i += 500 {
			ops := []Op{}
			for j := i; j < min(i+500, stuck); j++ {
				ops = append(ops, Put(leftEntry(leftSlot|j+1), AppendPurge(nil, Purge{End: 1})))
			}
			r.txn(r.l, Txn{Ops: ops}, 10+i)
			r.settle()
		}
		r.host(3 * int(stuck))
		if p, _ := r.oldest(); p.Files != int(min(stuck, purgeLeft)) {
			t.Fatalf("the purger remembers %d of %d stuck entries", p.Files, stuck)
		}
		r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(slot|1), AppendPurge(nil, Purge{End: 1})), Put(leftEntry(slot|2), AppendPurge(nil, Purge{End: PurgeProgress + 10})),
			Put(leftEntry(slot|3), AppendPurge(nil, Purge{End: 1}))}}, 9000)
		r.settle()
		for range 10 {
			r.host(3 * purgeLeft)
		}
		_, long := r.entry(slot | 2)
		_, short := r.entry(slot | 3)
		if long || short {
			t.Errorf("with %d stuck entries the long entry is pending %v and the short one after it %v, though every chunk of theirs serves", stuck, long, short)
		}
	}
}

// Every entry whose chunks serve gets its turn, models/purge's FairTurnsSpec, whatever stands before it on the lists:
// stuck entries, more than the purger remembers, and long ones, on several slots, with more added as it runs.
func TestEveryEntryThatCanBePurgedGetsItsTurn(t *testing.T) {
	seeds.Run(t, 0, 40, func(seed uint64) {
		rng := rand.New(rand.NewPCG(seed, 0))
		stuck := map[uint64]bool{}
		r := newLeftRig(t, func(p PurgePunch) bool { return stuck[p.Inode] && p.Index%3 == 2 }, nil)
		r.sv.window, r.sv.every, r.sv.remember = 2, 4, rng.IntN(4)
		token := uint64(100)
		add := func() {
			ops := []Op{}
			for range 1 + rng.IntN(8) {
				ino := (1+rng.Uint64N(3))*leftSlot | 1 + rng.Uint64N(300)
				if _, ok := r.entry(ino); ok {
					continue
				}
				if stuck[ino] = rng.IntN(3) == 0; stuck[ino] {
					ops = append(ops, Put(leftEntry(ino), AppendPurge(nil, Purge{End: 3 + rng.Uint64N(6)})))
				} else {
					ops = append(ops, Put(leftEntry(ino), AppendPurge(nil, Purge{End: 1 + rng.Uint64N(12)})))
				}
			}
			if len(ops) == 0 {
				return
			}
			token++
			r.txn(r.l, Txn{Ops: ops}, token)
			r.settle()
		}
		for range 6 {
			add()
			r.turns(rng.IntN(20), PurgeIdle)
		}
		r.turns(1500, PurgeIdle)
		var left []string
		for ino := range uint64(3 * 300) {
			ino = (1+ino/300)*leftSlot | 1 + ino%300
			if e, ok := r.entry(ino); ok != stuck[ino] {
				left = append(left, fmt.Sprintf("%#x, stuck %v: pending %v, %+v", ino, stuck[ino], ok, e))
			}
		}
		if len(left) > 0 {
			t.Errorf("seed %d, %d entries remembered: %v", seed, r.sv.remember, left)
		}
	})
}

// A stuck entry is left at the cost of one punch a try once it was tried twice, however many of its chunks serve: the
// chunks before the stuck one are recorded, and those after it wait for it.
func TestAStuckEntryIsTriedAgainWithOnePunch(t *testing.T) {
	const file = leftSlot | 3
	for _, bad := range []uint32{0, 7, 15} {
		r := newLeftRig(t, func(p PurgePunch) bool { return p.Index == bad }, map[uint64]Purge{file: {End: 16}})
		r.until(2*PurgeRetry + PurgeRetry/2)
		r.sent = nil
		r.until(r.now + 5*PurgeRetry)
		if n := len(r.sent); n < 4 || n > 6 || slices.ContainsFunc(r.sent, func(p PurgePunch) bool { return p.Index != bad }) {
			t.Errorf("chunk %d stuck: %d punches in five tries: %+v", bad, n, r.sent)
		}
	}
}

// An entry added behind more waiting ones than a read takes is purged at once: the pass reads on past a read that gives
// no run.
func TestAnEntryAddedBehindWaitingOnesIsPurged(t *testing.T) {
	es := map[uint64]Purge{}
	for i := range uint64(2*PurgeRun + 10) {
		es[leftSlot|i+1] = Purge{End: 1}
	}
	r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode != leftSlot|5000 }, es)
	// drain runs the purger as a host does, many turns at one time, so no entry it left is due again meanwhile.
	drain := func() {
		r.call(r.l, func(ctx *core.Context, out *Output) {
			for range 3 * len(es) {
				for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
					if r.stuck(p) {
						r.sv.PunchLeft(p.Token, LeftUnfound)
					} else {
						r.sv.Punched(p.Token, true)
					}
				}
			}
		})
	}
	drain()
	if p, ok := r.oldest(); !ok || p.Files != len(es) {
		t.Fatalf("the purger left %+v, want %d files", p, len(es))
	}
	r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(leftSlot|5000), AppendPurge(nil, Purge{End: 1}))}}, 2)
	r.settle()
	r.now += 2 * PurgeIdle
	r.renewLeases()
	drain()
	r.settle()
	if _, ok := r.entry(leftSlot | 5000); ok {
		t.Error("the entry is still pending")
	}
}

// Of two stuck chunks far into an entry the first one counts, whichever was given up last: progress recorded up to the
// second would leave the first one's chunk for good.
func TestProgressStopsAtTheFirstOfTwoStuckChunks(t *testing.T) {
	const file = leftSlot | 3
	stuck := true
	r := newLeftRig(t, func(p PurgePunch) bool { return stuck && (p.Index == 150 || p.Index == 152) }, map[uint64]Purge{file: {End: 200}})
	r.turns(30, 1000)
	if e, ok := r.entry(file); !ok || e.Start != 150*core.ChunkSize {
		t.Fatalf("the entry left at chunks 150 and 152 is %+v, %v", e, ok)
	}
	if p, _ := r.oldest(); p.Chunk != 150 {
		t.Errorf("the purger names chunk %d", p.Chunk)
	}
}

// As it is when the later chunk's punch is given up first, as one on a group already silent is.
func TestProgressStopsAtTheFirstStuckChunkGivenUpLast(t *testing.T) {
	const file = leftSlot | 3
	r := newLeftRig(t, func(PurgePunch) bool { return false }, map[uint64]Purge{file: {End: 200}})
	for range 60 {
		r.call(r.l, func(ctx *core.Context, out *Output) {
			sent := purgeHeld(ctx, r.sv, r.n[r.l].s, out)
			for i := len(sent) - 1; i >= 0; i-- {
				if x := sent[i].Index; x == 150 || x == 152 {
					r.sv.PunchLeft(sent[i].Token, LeftSilent)
				} else {
					r.sv.Punched(sent[i].Token, true)
				}
			}
		})
		r.settle()
		for _, pt := range slices.Clone(r.sv.pending) {
			if a, ok := r.n[r.l].answers[pt.token]; ok {
				r.sv.purgeAnswered(&a)
			}
		}
		r.renewLeases()
	}
	if e, ok := r.entry(file); !ok || e.Start != 150*core.ChunkSize {
		t.Errorf("the entry left at chunks 150 and 152 is %+v, %v", e, ok)
	}
}

// An entry left alone in its run leaves nothing to remove: no Txn is proposed for it.
func TestARunOfOneLeftEntryProposesNoTxn(t *testing.T) {
	r := newLeftRig(t, func(PurgePunch) bool { return true }, map[uint64]Purge{leftSlot | 3: {End: 1}})
	r.turns(1, 1000)
	before := r.sv.next
	r.turns(5, 1000)
	if n := r.sv.next - before; n != 0 {
		t.Errorf("%d Txns or punches after the entry was left", n)
	}
}

// New entries on both sides of one that waits are removed in one run: the check of the gap between them is not for the
// one that stays, and a removal it failed would have their chunks punched again.
func TestEntriesAroundAWaitingOneAreRemoved(t *testing.T) {
	r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode == leftSlot|5 }, map[uint64]Purge{leftSlot | 5: {End: 1}})
	r.turns(5, 1000)
	r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(leftSlot|3), AppendPurge(nil, Purge{End: 1})), Put(leftEntry(leftSlot|7), AppendPurge(nil, Purge{End: 1}))}}, 2)
	r.settle()
	r.sent = nil
	r.turns(10, 1000)
	if len(r.sent) != 2 {
		t.Errorf("%d punches for two chunks: %+v", len(r.sent), r.sent)
	}
	for _, ino := range []uint64{3, 7} {
		if _, ok := r.entry(leftSlot | ino); ok {
			t.Errorf("entry %d is still pending", ino)
		}
	}
	if _, ok := r.entry(leftSlot | 5); !ok {
		t.Error("the stuck entry is gone")
	}
}

// A placement group answers as the purger records how far it got in the entry it is about to leave for it: the entry is
// tried again at once, as one already left is, not after PurgeRetry.
func TestAnEntryLeftAsItsGroupAnswersIsTriedAgainAtOnce(t *testing.T) {
	const file, bad = leftSlot | 3, 150
	stuck := true
	r := newLeftRig(t, func(p PurgePunch) bool { return stuck && p.Index == bad }, map[uint64]Purge{file: {End: 200}})
	recording := func() bool {
		return slices.ContainsFunc(r.sv.purgers, func(p purger) bool { return p.leaving && p.txn != 0 })
	}
	for i := 0; !recording(); i++ {
		if i == 100 {
			t.Fatal("the purger recorded no progress before it left the entry")
		}
		r.call(r.l, func(ctx *core.Context, out *Output) {
			for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
				if r.stuck(p) {
					r.sv.PunchLeft(p.Token, LeftSilent)
				} else {
					r.sv.Punched(p.Token, true)
				}
			}
		})
	}
	stuck = false
	r.sv.PurgeAgain(r.n[r.l].s.group)
	r.settle()
	r.turns(20, 1000)
	if e, ok := r.entry(file); ok {
		t.Errorf("20 ms after its chunk's group answered the entry is %+v", e)
	}
}

// Files deleted all the while, each with an entry between two of the run the purger is at, fail the check of the run's
// removal every time. The run's own entries go all the same.
func TestEntriesAddedInsideEveryRunHoldNoneUpForGood(t *testing.T) {
	const first, last = leftSlot | 1, leftSlot | 5000
	r := newLeftRig(t, func(PurgePunch) bool { return false }, map[uint64]Purge{first: {End: 1}, last: {End: 1}})
	pending := func(ino uint64) bool { _, ok := r.entry(ino); return ok }
	turns, added := 0, uint64(0)
	for ; turns < 200 && (pending(first) || pending(last)); turns++ {
		if i := slices.IndexFunc(r.sv.purgers, func(p purger) bool { return len(p.run) > 1 }); i >= 0 {
			added++
			between := purgeInode(r.sv.purgers[i].run[1].key) - added
			r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(between), AppendPurge(nil, Purge{End: 1}))}}, 100+added)
			r.settle()
		}
		r.turns(1, 1000)
	}
	t.Logf("%d turns, %d entries added", turns, added)
	if turns == 200 {
		t.Errorf("after %d turns entry %#x is pending %v and %#x %v", turns, first, pending(first), last, pending(last))
	}
}

// A run that ends before an entry, as the last run's removal failed its check, asks nothing of that entry's file: its
// mounts, which answered its drain, are asked no more before its turn.
func TestARunCutShortAsksForNoDrainAnew(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	entry := func(ino uint64) *Key {
		return &Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino}
	}
	put := func(ino, id uint64) {
		o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(entry(ino)), AppendPurge(nil, Purge{End: 1}))}}, id)
		o.c.settle()
	}
	put(regFile, 3)
	o.purge()
	o.reg(RegDrained, 1)
	put(regFile-1, 4)
	begun := o.sv.reg.lastDrain
	o.sv.purgers[0].most = 1
	o.run()
	if o.has(entry(regFile)) || o.has(entry(regFile-1)) || o.sv.reg.lastDrain != begun {
		t.Errorf("the entries are pending %v and %v after %d more drains", o.has(entry(regFile-1)), o.has(entry(regFile)), o.sv.reg.lastDrain-begun)
	}
}
