package meta

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// leftRig is a group whose leader's purger runs entries put in volume 1, where a punch stuck reports is given up by
// the purger's host, unfound, and any other is answered OK.
type leftRig struct {
	*group
	l     int
	sv    *Server
	stuck func(PurgePunch) bool
	sent  []PurgePunch
	// ops is the most ops of a Txn the purger proposed.
	ops int
}

func newLeftRig(t *testing.T, stuck func(PurgePunch) bool, entries map[uint64]Purge) *leftRig {
	r := &leftRig{group: newGroup(t, 3, false), sv: NewServer(), stuck: stuck}
	r.renewLeases()
	r.l = r.elect()
	r.heartbeat()
	ops := []Op{putRecord(1, 1)}
	for ino, e := range entries {
		ops = append(ops, Put(leftEntry(ino), AppendPurge(nil, e)))
	}
	r.txn(r.l, Txn{Ops: ops}, 1)
	r.settle()
	return r
}

func leftEntry(ino uint64) []byte {
	return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: ino >> SeqBits << SeqBits, Tag: SlotPurge, ID: ino})
}

func (r *leftRig) entry(ino uint64) (Purge, bool) {
	var sc ScanResult
	if err := r.n[r.l].s.Scan(leftEntry(ino), after(leftEntry(ino)), 1, &sc); err != nil || len(sc.KVs) == 0 {
		return Purge{}, false
	}
	e, err := DecodePurge(sc.KVs[0].Value)
	return e, err == nil
}

// turns calls the purger n times, by apart, answering what it sent the time before.
func (r *leftRig) turns(n int, by core.Tick) {
	for range n {
		r.call(r.l, func(ctx *core.Context, out *Output) {
			for _, p := range purgeHeld(ctx, r.sv, r.n[r.l].s, out) {
				r.sent = append(r.sent, p)
				if r.stuck(p) {
					r.sv.PunchLeft(p.Token, LeftUnfound)
				} else {
					r.sv.Punched(p.Token, true)
				}
			}
			r.ops = max(r.ops, len(r.sv.pt.Ops))
		})
		r.settle()
		for _, pt := range slices.Clone(r.sv.pending) {
			if a, ok := r.n[r.l].answers[pt.token]; ok {
				r.sv.purgeAnswered(&a)
			}
		}
		r.now += by
		r.renewLeases()
	}
}

// until calls the purger until the time is at.
func (r *leftRig) until(at core.Tick) {
	for r.now < at {
		r.turns(1, PurgeIdle)
	}
}

func (r *leftRig) oldest() (p PurgeLeft, ok bool) {
	r.call(r.l, func(ctx *core.Context, _ *Output) { p, ok = r.sv.OldestLeft(ctx, r.n[r.l].s.group) })
	return p, ok
}

func (r *leftRig) leftFor(t *testing.T) core.Tick {
	p, ok := r.oldest()
	if !ok {
		t.Fatal("the purger left no entry")
	}
	return p.For
}

const leftSlot = uint64(1) << SeqBits

// With every other entry of a slot stuck, a run's removal takes the ones it finished and spares those it left between
// them, in at most two ops an entry it took. Planted (removeLeft), it takes the ones it left too, whose chunks stay
// for good (neg-skip-removed).
func TestARunsRemovalSparesTheEntriesItLeft(t *testing.T) {
	const n = 100
	for _, plant := range []bool{false, true} {
		es := map[uint64]Purge{}
		for i := range uint64(n) {
			es[leftSlot|i+1] = Purge{End: 1}
		}
		r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode%2 == 0 }, es)
		r.sv.pplant.removeLeft = plant
		r.turns(2*n, 1000)
		lost, left := 0, 0
		for i := range uint64(n) {
			_, ok := r.entry(leftSlot | i + 1)
			if (i+1)%2 == 0 && !ok {
				lost++
			} else if (i+1)%2 != 0 && ok {
				left++
			}
		}
		if left != 0 || (lost > 0) != plant || r.ops > 2*n/2 {
			t.Errorf("planted %v: %d finished entries are left, %d stuck ones are gone, the largest Txn has %d ops", plant, left, lost, r.ops)
		}
	}
}

// A slot whose first entries, more than one read takes, are all stuck hides no entry after them.
func TestMoreStuckEntriesThanAReadTakesHideNoLaterOne(t *testing.T) {
	es := map[uint64]Purge{leftSlot | 5000: {End: 1}}
	for i := range uint64(2*PurgeRun + 10) {
		es[leftSlot|i+1] = Purge{End: 1}
	}
	r := newLeftRig(t, func(p PurgePunch) bool { return p.Inode != leftSlot|5000 }, es)
	r.turns(3*PurgeRun, 1000)
	if _, ok := r.entry(leftSlot | 5000); ok {
		t.Error("the entry after the stuck ones is still pending")
	}
	if p, ok := r.oldest(); !ok || p.Files != 2*PurgeRun+10 {
		t.Errorf("the purger says it left %+v, %v", p, ok)
	}
}

// An entry with a stuck chunk far into it is tried again from that chunk, not from its first: only after PurgeRetry,
// or at once after PurgeAgain, as the chunk's group serves again. Then it goes.
func TestALeftEntryIsTriedAgainFromItsFirstStuckChunk(t *testing.T) {
	const file, bad = leftSlot | 3, 150
	stuck := true
	r := newLeftRig(t, func(p PurgePunch) bool { return stuck && p.Index == bad }, map[uint64]Purge{file: {End: 200}})
	r.turns(30, 1000)
	if e, ok := r.entry(file); !ok || e.Start != bad*core.ChunkSize {
		t.Fatalf("the entry left at chunk %d is %+v, %v", bad, e, ok)
	}
	if p, ok := r.oldest(); !ok || p.Inode != file || p.Chunk != bad || p.Why != LeftUnfound || p.Pool != 1 {
		t.Fatalf("the purger says it left %+v, %v", p, ok)
	}
	due := r.now - r.leftFor(t) + PurgeRetry
	r.sent = r.sent[:0]
	r.until(due - core.Tick(1_000_000))
	if len(r.sent) != 0 {
		t.Fatalf("the entry was tried again before PurgeRetry: %+v", r.sent[0])
	}
	r.until(due + core.Tick(1_000_000))
	if len(r.sent) == 0 || r.sent[0].Index != bad {
		t.Fatalf("after PurgeRetry the purger sent %+v", r.sent)
	}
	if p, ok := r.oldest(); !ok || p.For < PurgeRetry {
		t.Errorf("tried again, the entry waits for %d us", p.For)
	}
	stuck = false
	r.sv.PurgeAgain(r.n[r.l].s.group)
	r.turns(20, 1000)
	if e, ok := r.entry(file); ok {
		t.Fatalf("with its chunk serving, the entry is %+v", e)
	}
	if p, ok := r.oldest(); ok {
		t.Errorf("with the entry gone the purger says it left %+v", p)
	}
}

// An entry the purger left that goes another way than by a purge, as with its volume, is no longer reported.
func TestALeftEntryDeletedWithItsVolumeIsForgotten(t *testing.T) {
	const file = leftSlot | 3
	r := newLeftRig(t, func(PurgePunch) bool { return true }, map[uint64]Purge{file: {End: 1}})
	r.turns(5, PurgeIdle)
	if _, ok := r.oldest(); !ok {
		t.Fatal("the purger left no entry")
	}
	r.txn(r.l, Txn{Ops: []Op{DeleteRange(leftEntry(file), after(leftEntry(file)))}}, 2)
	r.settle()
	r.until(r.now + 3*PurgeRetry)
	if p, ok := r.oldest(); ok {
		t.Errorf("with the entry gone the purger says it left %+v", p)
	}
}

// An entry that does not decode, a truncate's that names no space among them, stays on the list, whatever it may mean
// to a later version, and the purger names its file.
func TestAnEntryThatCannotBeReadStaysAndIsNamed(t *testing.T) {
	const file = leftSlot | 3
	for _, v := range [][]byte{{1, 2, 3}, make([]byte, PurgeBytes), append(make([]byte, PurgeBytes), 9), make([]byte, PurgeBytes+PurgeHoleBytes)} {
		r := newLeftRig(t, func(PurgePunch) bool { return false }, map[uint64]Purge{leftSlot | 4: {End: 1}})
		r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), v)}}, 2)
		r.settle()
		r.until(r.now + 3*PurgeRetry)
		var sc ScanResult
		if err := r.n[r.l].s.Scan(leftEntry(file), after(leftEntry(leftSlot|9)), 9, &sc); err != nil || len(sc.KVs) != 1 || !bytes.Equal(sc.KVs[0].Value, v) {
			t.Fatalf("entry %x: the list holds %+v, %v", v, sc.KVs, err)
		}
		if p, ok := r.oldest(); ok {
			t.Fatalf("entry %x: the purger says it waits for a chunk: %+v", v, p)
		}
		if p, ok := r.oldestUnread(); !ok || p.Inode != file || p.Volume != 1 || p.Files != 1 || p.For < PurgeRetry {
			t.Fatalf("entry %x: the purger names %+v, %v as unread", v, p, ok)
		}
		r.txn(r.l, Txn{Ops: []Op{Delete(leftEntry(file))}}, 3)
		r.settle()
		r.until(r.now + 3*PurgeRetry)
		if p, ok := r.oldestUnread(); ok {
			t.Fatalf("entry %x is gone and the purger names %+v", v, p)
		}
	}
}

func (r *leftRig) oldestUnread() (p PurgeLeft, ok bool) {
	r.call(r.l, func(ctx *core.Context, _ *Output) { p, ok = r.sv.OldestUnread(ctx, r.n[r.l].s.group) })
	return p, ok
}

// A file is named by what its purge entry is now: one left for a chunk that another version replaced by one that does
// not decode, and the other way round, each for as long as it has been so.
func TestAnEntryReplacedIsNamedByWhatItIsNow(t *testing.T) {
	const file = leftSlot | 3
	whole, bad := AppendPurge(nil, Purge{End: 1}), []byte{1, 2, 3}
	for _, c := range []struct {
		name        string
		first, then []byte
		wantUnread  bool
	}{{"left, then unreadable", whole, bad, true}, {"unreadable, then left", bad, whole, false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newLeftRig(t, func(PurgePunch) bool { return true }, nil)
			r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), c.first)}}, 2)
			r.settle()
			r.until(r.now + 3*PurgeRetry)
			r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), c.then)}}, 3)
			r.settle()
			r.until(r.now + PurgeRetry/2)
			l, left := r.oldest()
			u, unread := r.oldestUnread()
			if left == c.wantUnread || unread != c.wantUnread {
				t.Fatalf("the purger names %+v, %v as left for a chunk and %+v, %v as unread", l, left, u, unread)
			}
			if got := max(l.For, u.For); got > PurgeRetry {
				t.Errorf("an entry replaced %d us ago is named as waiting for %d", PurgeRetry/2, got)
			}
		})
	}
}

// However many entries can't be read, a file whose chunk can't be freed is named, and that chunk is tried again after
// PurgeRetry alone, not on every pass.
func TestEntriesThatCannotBeReadCrowdOutNoFileLeftForAChunk(t *testing.T) {
	const file, n = leftSlot | 5000, purgeUnread + 10
	r := newLeftRig(t, func(PurgePunch) bool { return true }, nil)
	r.sv.remember = 2
	ops := []Op{Put(leftEntry(file), AppendPurge(nil, Purge{End: 1}))}
	for i := range uint64(n) {
		ops = append(ops, Put(leftEntry(leftSlot|i+1), []byte{1}))
	}
	r.txn(r.l, Txn{Ops: ops}, 2)
	r.settle()
	r.turns(n, 1000)
	r.sent = nil
	r.turns(20, PurgeIdle)
	if p, ok := r.oldest(); !ok || p.Inode != file || p.Files != 1 {
		t.Errorf("the purger names %+v, %v as left for a chunk", p, ok)
	}
	if len(r.sent) > 0 {
		t.Errorf("the stuck chunk was tried %d times within PurgeRetry", len(r.sent))
	}
	if p, ok := r.oldestUnread(); !ok || p.Files != purgeUnread {
		t.Errorf("the purger names %+v, %v as unread, want %d files", p, ok, purgeUnread)
	}
}
