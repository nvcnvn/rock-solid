package meta

import (
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// host runs the purger as a device does, up to turns turns at one time, then has what it proposed commit and answered.
func (r *leftRig) host(turns int) {
	r.call(r.l, func(ctx *core.Context, out *Output) {
		for range turns {
			for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
				if r.stuck(p) {
					r.sv.PunchLeft(p.Token, true)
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
func TestReviewALongEntryBehindAStuckOneNotRememberedIsPurged(t *testing.T) {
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
		from := r.now
		for range 10 {
			r.host(3 * purgeLeft)
		}
		_, long := r.entry(slot | 2)
		_, short := r.entry(slot | 3)
		t.Logf("%d stuck: after %d s the long entry is pending %v, a short one after it %v", stuck, (r.now-from)/1_000_000, long, short)
		if long {
			t.Errorf("with %d stuck entries the long entry, every chunk of which serves, is still pending", stuck)
		}
	}
}

// How often the purger sends punches for stuck entries, over 30 s: chunks that serve are punched again on every try.
func TestReviewWhatStuckEntriesCost(t *testing.T) {
	for _, c := range []struct {
		files, chunks, bad uint32
	}{{100, 1, 0}, {100, 16, 15}, {100, 16, 0}} {
		es := map[uint64]Purge{}
		for i := range uint64(c.files) {
			es[leftSlot|i+1] = Purge{End: uint64(c.chunks)}
		}
		r := newLeftRig(t, func(p PurgePunch) bool { return p.Index == c.bad }, es)
		r.until(r.now + core.Tick(1_000_000))
		r.sent = nil
		from := r.now
		r.until(r.now + 3*PurgeRetry)
		again := 0
		for _, p := range r.sent {
			if p.Index != c.bad {
				again++
			}
		}
		t.Logf("%d files of %d chunks, chunk %d stuck: %d punches in %d s, %d of chunks already freed", c.files, c.chunks, c.bad, len(r.sent), (r.now-from)/1_000_000, again)
	}
}

// What a pass costs with more stuck entries than the purger remembers: each one past purgeLeft takes a turn on every
// pass, 100 ms after the last, and node's purge runs up to 64 turns in a call, one call per metadata message.
func TestReviewAPassOverMoreStuckEntriesThanItRemembers(t *testing.T) {
	for _, stuck := range []uint64{4000, 20000} {
		r := newLeftRig(t, func(PurgePunch) bool { return true }, nil)
		for i := uint64(0); i < stuck; i += 500 {
			ops := []Op{}
			for j := i; j < min(i+500, stuck); j++ {
				ops = append(ops, Put(leftEntry(leftSlot|j+1), AppendPurge(nil, Purge{End: 1})))
			}
			r.txn(r.l, Txn{Ops: ops}, 10+i)
			r.settle()
		}
		pass := func() (sent int, took time.Duration) {
			from := time.Now()
			r.call(r.l, func(ctx *core.Context, out *Output) {
				for range 3 * stuck {
					for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
						sent++
						r.sv.PunchLeft(p.Token, true)
					}
				}
			})
			return sent, time.Since(from)
		}
		pass()
		r.now += 2 * PurgeIdle
		r.renewLeases()
		sent, took := pass()
		t.Logf("%d stuck entries: a pass 200 ms after the first tries %d of them again, in %v", stuck, sent, took)
	}
}

// An entry added behind more waiting ones than a read takes is purged at once: the pass reads on past a read that gives
// no run.
func TestReviewAnEntryAddedBehindWaitingOnesIsPurged(t *testing.T) {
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
						r.sv.PunchLeft(p.Token, true)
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
func TestReviewProgressStopsAtTheFirstOfTwoStuckChunks(t *testing.T) {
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

// An entry left alone in its run leaves nothing to remove: no Txn is proposed for it.
func TestReviewARunOfOneLeftEntryProposesNoTxn(t *testing.T) {
	r := newLeftRig(t, func(PurgePunch) bool { return true }, map[uint64]Purge{leftSlot | 3: {End: 1}})
	r.turns(1, 1000)
	before := r.sv.next
	r.turns(5, 1000)
	if n := r.sv.next - before; n != 0 {
		t.Errorf("%d Txns or punches after the entry was left", n)
	}
}

// As it is when the later chunk's punch is given up first, as one on a group already silent is.
func TestReviewProgressStopsAtTheFirstStuckChunkGivenUpLast(t *testing.T) {
	const file = leftSlot | 3
	r := newLeftRig(t, func(PurgePunch) bool { return false }, map[uint64]Purge{file: {End: 200}})
	for range 60 {
		r.call(r.l, func(ctx *core.Context, out *Output) {
			sent := purgeHeld(ctx, r.sv, r.n[r.l].s, out)
			for i := len(sent) - 1; i >= 0; i-- {
				if x := sent[i].Index; x == 150 || x == 152 {
					r.sv.PunchLeft(sent[i].Token, false)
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

// New entries on both sides of one that waits are removed in one run: the check of the gap between them is not for the
// one that stays.
func TestReviewEntriesAroundAWaitingOneAreRemoved(t *testing.T) {
	r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode == leftSlot|5 }, map[uint64]Purge{leftSlot | 5: {End: 1}})
	r.turns(5, 1000)
	r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(leftSlot|3), AppendPurge(nil, Purge{End: 1})), Put(leftEntry(leftSlot|7), AppendPurge(nil, Purge{End: 1}))}}, 2)
	r.settle()
	r.turns(10, 1000)
	for _, ino := range []uint64{3, 7} {
		if _, ok := r.entry(leftSlot | ino); ok {
			t.Errorf("entry %d is still pending", ino)
		}
	}
	if _, ok := r.entry(leftSlot | 5); !ok {
		t.Error("the stuck entry is gone")
	}
}

// A punch answered with an error, as a store with no free segment answers it (StatusNoSpace), abandons the whole run,
// which the next pass reads again: no other file of the run is purged as long as the answer stays.
func TestReviewAPunchAnsweredWithAnErrorHoldsUpOnlyItsFile(t *testing.T) {
	r := newLeftRig(t, func(PurgePunch) bool { return false }, map[uint64]Purge{leftSlot | 3: {End: 1}, leftSlot | 4: {End: 1}, 2*leftSlot | 3: {End: 1}})
	for range 300 {
		r.call(r.l, func(ctx *core.Context, out *Output) {
			for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
				r.sv.Punched(p.Token, p.Inode != leftSlot|3)
			}
		})
		r.settle()
		for _, pt := range slices.Clone(r.sv.pending) {
			if a, ok := r.n[r.l].answers[pt.token]; ok {
				r.sv.purgeAnswered(&a)
			}
		}
		r.now += PurgeIdle
		r.renewLeases()
	}
	for _, ino := range []uint64{leftSlot | 4, 2*leftSlot | 3} {
		if _, ok := r.entry(ino); ok {
			t.Errorf("after %d s entry %#x is still pending behind the one whose punch fails", 300*PurgeIdle/1_000_000, ino)
		}
	}
}

// In that state the purger never idles, and each turn reads past every entry that waits: the time a device's loop spends
// in one call, 64 turns (node's purgeTurns), which it makes for every metadata message, beside that of a purger that has
// no long entry to run.
func TestReviewACallOfAStarvedPurger(t *testing.T) {
	for _, c := range []struct {
		stuck uint64
		long  bool
	}{{purgeLeft + 10, false}, {purgeLeft + 10, true}, {20000, true}} {
		const slot = 2 * leftSlot
		r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode != slot|2 }, nil)
		for i := uint64(0); i < c.stuck; i += 500 {
			ops := []Op{}
			for j := i; j < min(i+500, c.stuck); j++ {
				ops = append(ops, Put(leftEntry(leftSlot|j+1), AppendPurge(nil, Purge{End: 1})))
			}
			r.txn(r.l, Txn{Ops: ops}, 10+i)
			r.settle()
		}
		r.host(3 * int(c.stuck))
		ops := []Op{Put(leftEntry(slot|1), AppendPurge(nil, Purge{End: 1}))}
		if c.long {
			ops = append(ops, Put(leftEntry(slot|2), AppendPurge(nil, Purge{End: PurgeProgress + 10})))
		}
		r.txn(r.l, Txn{Ops: ops}, 90000)
		r.settle()
		r.host(3 * int(c.stuck))
		const calls = 200
		var worst, sum time.Duration
		r.call(r.l, func(ctx *core.Context, out *Output) {
			for range calls {
				from := time.Now()
				for range 64 {
					ps := purgeHeld(ctx, r.sv, r.n[r.l].s, out)
					for _, p := range ps {
						r.sv.PunchLeft(p.Token, true)
					}
					if len(ps) == 0 {
						break
					}
				}
				took := time.Since(from)
				worst, sum = max(worst, took), sum+took
			}
		})
		t.Logf("%d stuck, a long entry behind them %v: a call takes %v, the longest %v", c.stuck, c.long, sum/calls, worst)
	}
}
