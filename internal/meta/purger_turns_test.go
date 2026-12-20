package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A long entry's punching rate does not fall with the number of slots in its group that have no
// purge entry.
func TestALongPurgeEntrysRateDoesNotFallWithTheGroupsSlots(t *testing.T) {
	for _, slots := range []uint64{1, 2048} {
		c := newGroup(t, 3, false)
		c.renewLeases()
		l := c.elect()
		c.heartbeat()
		long := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
		ops := []Op{putRecord(1, 1), Put(long, AppendPurge(nil, Purge{Start: 0, End: 1 << 22}))}
		for s := uint64(2); s < 2+slots; s++ {
			ops = append(ops, Put(mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: s<<SeqBits | 1, Tag: InodeAttr}), []byte{1}))
		}
		c.txn(l, Txn{Ops: ops}, 1)
		c.settle()
		sv := NewServer()
		var ps []PurgePunch
		punched := 0
		for range 400 {
			c.call(l, func(ctx *core.Context, out *Output) {
				for _, p := range ps {
					sv.Punched(p.Token, true)
				}
				ps = purgeHeld(ctx, sv, c.n[l].s, out)
			})
			punched += len(ps)
			c.settle()
			for _, pt := range slices.Clone(sv.pending) {
				if a, ok := c.n[l].answers[pt.token]; ok {
					sv.purgeAnswered(&a)
				}
			}
		}
		t.Logf("%d other slots: %d punches in 400 purger calls", slots, punched)
		if punched < 400*PurgeWindow/2 {
			t.Errorf("with %d other slots the long entry got %d punches in 400 purger calls, want at least %d", slots, punched, 400*PurgeWindow/2)
		}
	}
}

// Long entries take turns: two in one slot, and one in each of four slots, each record progress
// within a few turns of each other, and a short entry behind them all is removed.
func TestLongPurgeEntriesTakeTurns(t *testing.T) {
	for _, layout := range [][][2]uint64{{{1, 3}, {1, 4}, {1, 5}}, {{1, 3}, {2, 3}, {3, 3}, {4, 3}, {4, 4}}} {
		c := newGroup(t, 3, false)
		c.renewLeases()
		l := c.elect()
		c.heartbeat()
		var keys [][]byte
		ops := []Op{putRecord(1, 1)}
		for i, sl := range layout {
			k := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: sl[0] << SeqBits, Tag: SlotPurge, ID: sl[0]<<SeqBits | sl[1]})
			end := uint64(1 << 22)
			if i == len(layout)-1 {
				end = 1
			}
			keys = append(keys, k)
			ops = append(ops, Put(k, AppendPurge(nil, Purge{Start: 0, End: end})))
		}
		c.txn(l, Txn{Ops: ops}, 1)
		c.settle()
		sv := NewServer()
		var ps []PurgePunch
		for range 400 {
			c.call(l, func(ctx *core.Context, out *Output) {
				for _, p := range ps {
					sv.Punched(p.Token, true)
				}
				ps = purgeHeld(ctx, sv, c.n[l].s, out)
			})
			c.settle()
			for _, pt := range slices.Clone(sv.pending) {
				if a, ok := c.n[l].answers[pt.token]; ok {
					sv.purgeAnswered(&a)
				}
			}
		}
		var starts []uint64
		for _, k := range keys[:len(keys)-1] {
			var sc ScanResult
			if err := c.n[l].s.Scan(k, after(k), 1, &sc); err != nil || len(sc.KVs) == 0 {
				t.Fatalf("long entry %x gone", k)
			}
			e, _ := DecodePurge(sc.KVs[0].Value)
			starts = append(starts, e.Start/core.ChunkSize)
		}
		var sc ScanResult
		k := keys[len(keys)-1]
		if err := c.n[l].s.Scan(k, after(k), 1, &sc); err != nil || len(sc.KVs) != 0 {
			t.Fatalf("layout %v: the short entry is still pending; long starts %v", layout, starts)
		}
		t.Logf("layout %v: long entries at chunks %v", layout, starts)
		if lo, hi := slices.Min(starts), slices.Max(starts); lo < 2*PurgeProgress || hi-lo > PurgeProgress {
			t.Errorf("layout %v: long entries at chunks %v, want each past its second turn and within one turn of each other", layout, starts)
		}
	}
}

// A new leader resumes a long entry where its predecessor recorded progress.
func TestANewLeaderResumesALongEntryAtItsProgress(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	k := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(k, AppendPurge(nil, Purge{Start: 0, End: 1 << 22}))}}, 1)
	c.settle()
	sv := NewServer()
	var ps []PurgePunch
	for range 40 {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
	}
	var sc ScanResult
	if err := c.n[l].s.Scan(k, after(k), 1, &sc); err != nil || len(sc.KVs) == 0 {
		t.Fatal("entry gone")
	}
	e, _ := DecodePurge(sc.KVs[0].Value)
	c.cut[l] = true
	c.renewLeases()
	l2 := c.elect()
	c.heartbeat()
	c.settle()
	sv2 := NewServer()
	var first []PurgePunch
	for range 4 {
		c.call(l2, func(ctx *core.Context, out *Output) { first = append(first, purgeHeld(ctx, sv2, c.n[l2].s, out)...) })
		c.settle()
		if len(first) > 0 {
			break
		}
	}
	if e.Start == 0 || len(first) == 0 || uint64(first[0].Index) != e.Start/core.ChunkSize {
		t.Fatalf("recorded start chunk %d; the new leader's first punches %+v", e.Start/core.ChunkSize, first)
	}
}

// A short entry before a long one in its slot is removed, not punched again at each of the long
// one's turns: a long entry runs only first in its run (the mutant that drops that rule leaves
// the short entry, punched, behind the long one's records of progress).
func TestAShortEntryBeforeALongOneIsRemoved(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	short := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
	long := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 4})
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(short, AppendPurge(nil, Purge{Start: 0, End: 1})), Put(long, AppendPurge(nil, Purge{Start: 0, End: 1 << 22}))}}, 1)
	c.settle()
	sv := NewServer()
	var ps []PurgePunch
	for range 64 {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
	}
	var sc ScanResult
	if err := c.n[l].s.Scan(short, after(short), 1, &sc); err != nil || len(sc.KVs) != 0 {
		t.Fatal("after 64 purger rounds the short entry before a long one is still pending")
	}
	if err := c.n[l].s.Scan(long, after(long), 1, &sc); err != nil || len(sc.KVs) != 1 {
		t.Fatal("the long entry is gone")
	}
	if e, _ := DecodePurge(sc.KVs[0].Value); e.Start == 0 {
		t.Fatal("after 64 purger rounds the long entry behind a short one has recorded no progress")
	}
}

// The pass that starts a drain asks each mount once: a Free in the same instant, or a Purge
// after it, asks nothing more.
func TestADrainAskGoesOutOncePerReclaimGap(t *testing.T) {
	o := newOwner(t, regPlants{})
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
	o.purge()
	if got := o.drains(); len(got) != 2 {
		t.Fatalf("first pass asked %v", got)
	}
	o.step(func(*core.Context, *Output) {})
	if got := o.drains(); len(got) != 0 {
		t.Fatalf("a Free in the same instant asked %v again", got)
	}
	o.purge()
	if got := o.drains(); len(got) != 0 {
		t.Fatalf("a second Purge in the same instant asked %v again", got)
	}
}

// An entry that arrives while a long entry runs on past its first turns is removed within a
// turn of the long entry: the wake for it ends the long entry's turn at its next record.
func TestAnEntryAddedWhileALongOneRunsWaitsOneTurn(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	long := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 2 << SeqBits, Tag: SlotPurge, ID: 2<<SeqBits | 3})
	short := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 1 << SeqBits, Tag: SlotPurge, ID: 1<<SeqBits | 3})
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(long, AppendPurge(nil, Purge{Start: 0, End: 1 << 22}))}}, 1)
	c.settle()
	sv := NewServer()
	var ps []PurgePunch
	at := func(k []byte) (uint64, bool) {
		var sc ScanResult
		if err := c.n[l].s.Scan(k, after(k), 1, &sc); err != nil || len(sc.KVs) == 0 {
			return 0, false
		}
		e, _ := DecodePurge(sc.KVs[0].Value)
		return e.Start / core.ChunkSize, true
	}
	step := func() {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
	}
	for n, _ := at(long); n < 3*PurgeProgress; n, _ = at(long) {
		step()
	}
	c.txn(l, Txn{Ops: []Op{Put(short, AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 2)
	c.settle()
	sv.wake(c.n[l].s.group)
	from, _ := at(long)
	for range 200 {
		step()
		if _, ok := at(short); !ok {
			if n, _ := at(long); n-from > 2*PurgeProgress {
				t.Fatalf("the long entry moved from chunk %d to %d before the entry added beside it was removed", from, n)
			}
			return
		}
	}
	n, _ := at(long)
	t.Fatalf("200 purger calls after it was added the entry is pending; the long one moved from chunk %d to %d", from, n)
}

// A long truncate of an open file is drained once: the mounts that have it open answered the
// drain before its first punch, and the purger's own record of progress, which rewrites the
// entry, asks them nothing more.
func TestALongPurgeOfAnOpenFileDrainsItOnce(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	o.reg(RegOpen, 1)
	key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile})
	o.c.txn(o.l, Txn{Ops: []Op{Put(key, AppendPurge(nil, Purge{Start: 3, End: 3 * PurgeProgress}))}}, 3)
	o.c.settle()
	o.purge()
	if got := o.drains(); len(got) != 1 {
		t.Fatalf("the purger's first pass asked %v to drain, want session 1", got)
	}
	o.reg(RegDrained, 1)
	asks := 0
	var ps []PurgePunch
	for range 400 {
		o.c.call(o.l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				o.sv.Punched(p.Token, true)
			}
			o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
		})
		asks += len(o.drains())
		o.c.settle()
		for _, pt := range slices.Clone(o.sv.pending) {
			if a, ok := o.c.n[o.l].answers[pt.token]; ok {
				o.sv.purgeAnswered(&a)
			}
		}
		if !o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile}) {
			break
		}
	}
	if asks != 0 || o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile}) {
		t.Fatalf("after its drain answered, the purge of %d chunks asked %d more drains and is pending: %v", 3*PurgeProgress, asks, o.has(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile}))
	}
}

// A file of one block written at 16 TiB, its create's chunk 0 below, costs its purge the chunks
// it may hold, not its size: its entry punches chunks 0 and 4 Mi and goes, and a short entry
// behind it in its slot goes promptly too (generic/308, #217).
func TestASparseFilesPurgePunchesOnlyTheChunksItMayHold(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	slot := uint64(1) << SeqBits
	at := uint64(16<<40) / core.ChunkSize
	sparse := Attr{Mode: ModeFile | 0o644, Size: 16<<40 + core.BlockSize, AllocEnd: 1}
	sparse.Raise(at, at, 1)
	small := Attr{Mode: ModeFile | 0o644, Size: 10, AllocEnd: 1}
	f := FS{Volume: 1}
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1),
		Put(f.key(slot|3, InodeAttr, nil), AppendAttr(nil, &sparse)), Put(f.key(slot|4, InodeAttr, nil), AppendAttr(nil, &small))}}, 1)
	for i, a := range []*Attr{&sparse, &small} {
		if err := f.Free(slot|uint64(3+i), a, nil); err != nil {
			t.Fatal(err)
		}
		c.txn(l, f.Txn, uint64(2+i))
	}
	c.settle()
	sv := NewServer()
	var ps, punched []PurgePunch
	for range 16 {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		punched = append(punched, ps...)
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
	}
	var sc ScanResult
	lo, hi := appendSlotTag(nil, 1, slot, SlotPurge), appendSlotTag(nil, 1, slot, SlotPurge+1)
	if err := c.n[l].s.Scan(lo, hi, 2, &sc); err != nil || len(sc.KVs) != 0 {
		t.Fatalf("after 16 purger calls %d entries are pending, %d punches sent", len(sc.KVs), len(punched))
	}
	var got [][2]uint64
	for _, p := range punched {
		got = append(got, [2]uint64{p.Inode, uint64(p.Index)})
	}
	if want := [][2]uint64{{slot | 3, 0}, {slot | 3, at}, {slot | 4, 0}}; !slices.Equal(got, want) {
		t.Fatalf("punched (inode, chunk) %v, want %v", got, want)
	}
}

// A truncate to a byte inside the allocation's hole leaves an entry whose start chunk is in its
// hole: its first punch is the chunk past the hole, which may hold data from its first byte, so
// it punches that chunk whole, not from the start's offset in its own chunk.
func TestAnEntryStartingInItsHolePunchesTheChunkPastItWhole(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	slot := uint64(1) << SeqBits
	a := Attr{Mode: ModeFile | 0o644, Size: 4 * core.ChunkSize, AllocEnd: 1}
	a.Raise(3, 3, 1)
	b := a
	b.Size = core.ChunkSize + core.ChunkSize/2
	f := FS{Volume: 1}
	if err := f.Truncate(slot|3, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	p := putPurge(t, &f, slot|3)
	if p != (Purge{Start: b.Size, End: 4, HoleLo: 1, HoleHi: 3}) {
		t.Fatalf("a truncate into the hole of %+v put the purge entry %+v", a, p)
	}
	c.txn(l, Txn{Ops: []Op{putRecord(1, 1), Put(purgeKey(nil, 1, slot|3), AppendPurge(nil, p))}}, 1)
	c.settle()
	sv := NewServer()
	var ps, punched []PurgePunch
	for range 8 {
		c.call(l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				sv.Punched(p.Token, true)
			}
			ps = purgeHeld(ctx, sv, c.n[l].s, out)
		})
		punched = append(punched, ps...)
		c.settle()
		for _, pt := range slices.Clone(sv.pending) {
			if a, ok := c.n[l].answers[pt.token]; ok {
				sv.purgeAnswered(&a)
			}
		}
	}
	var got [][2]uint32
	for _, p := range punched {
		got = append(got, [2]uint32{p.Index, p.Off})
	}
	if want := [][2]uint32{{3, 0}}; !slices.Equal(got, want) {
		t.Fatalf("punched (chunk, offset) %v, want %v", got, want)
	}
}

// slotsOwner is newOwner with keys in slots more slots past the file's, and a purger that has
// gone halfway through a pass over them; call runs the purger once, answering its punches and
// Txns, and gone reports that the purge entry at key is removed.
func slotsOwner(t *testing.T, slots uint64) (o *owner, call func(), gone func([]byte) bool) {
	o = newOwner(t, regPlants{})
	o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{3}})
	var ops []Op
	for s := uint64(1); s <= slots; s++ {
		ops = append(ops, Put(mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: s<<SeqBits | 1, Tag: InodeAttr}), []byte{1}))
	}
	o.c.txn(o.l, Txn{Ops: ops}, 3)
	o.c.settle()
	var ps []PurgePunch
	call = func() {
		o.c.call(o.l, func(ctx *core.Context, out *Output) {
			for _, p := range ps {
				o.sv.Punched(p.Token, true)
			}
			o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil)
		})
		o.c.settle()
		for _, pt := range slices.Clone(o.sv.pending) {
			if a, ok := o.c.n[o.l].answers[pt.token]; ok {
				ctx := o.c.ctx(o.l)
				o.sv.Reply(&ctx, []Answer{a}, nil)
			}
		}
	}
	for range slots / purgeSeeks / 2 {
		call()
	}
	gone = func(key []byte) bool {
		var sc ScanResult
		return o.c.n[o.l].s.Scan(key, after(key), 1, &sc) == nil && len(sc.KVs) == 0
	}
	return o, call, gone
}

// A client's purge entry is removed within a few purger calls of its Txn however many slots, so
// directories, its group holds, and whatever long entry its slot holds before it: an extension
// waits for it (#213: generic/075 took 323 s after 3,189 directories, 7 s alone).
func TestAnEntryIsPurgedWithinAFewCallsOfItsTxnWhateverTheSlotCount(t *testing.T) {
	const slots = 4096
	o, call, gone := slotsOwner(t, slots)
	key := func(ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: slots / 4 << SeqBits, Tag: SlotPurge, ID: slots/4<<SeqBits | ino})
	}
	o.fs.Txn = Txn{Ops: []Op{Put(key(3), AppendPurge(nil, Purge{Start: 0, End: 1 << 22})), Put(key(4), AppendPurge(nil, Purge{Start: 0, End: 1}))}}
	o.propose()
	for range 3 {
		if call(); gone(key(4)) {
			return
		}
	}
	t.Fatalf("with %d slots, the entry is pending 3 purger calls after its Txn", slots)
}

// A truncate of an open file is purged within a few purger calls of its mount's drain answer
// however many slots its group holds.
func TestADrainedEntryIsPurgedWithinAFewCallsOfItsDrainWhateverTheSlotCount(t *testing.T) {
	const slots = 4096
	o, call, gone := slotsOwner(t, slots)
	o.reg(RegOpen, 1)
	a, b := regAttr, regAttr
	b.Size, b.AllocEnd = 3, 0
	if err := o.fs.SetAttr(regFile, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	o.propose()
	key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: regFile >> SeqBits << SeqBits, Tag: SlotPurge, ID: regFile})
	call()
	if gone(key) {
		t.Fatal("the truncate of an open file was purged before its drain")
	}
	o.reg(RegDrained, 1)
	for range 3 {
		if call(); gone(key) {
			return
		}
	}
	t.Fatalf("with %d slots, the truncate is pending 3 purger calls after its drain", slots)
}

// A long entry, and an entry whose wake was lost (a new leader, past the 64 remembered slots),
// still get their turns while clients keep putting short entries in other slots, one Txn per
// purger call: the pass must not wait for the woken slots to run dry.
func TestThePassIsNotStarvedByASteadyStreamOfWakes(t *testing.T) {
	const slots = 128
	o, call, gone := slotsOwner(t, slots)
	key := func(slot, ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: slot << SeqBits, Tag: SlotPurge, ID: slot<<SeqBits | ino})
	}
	long, lost := key(100, 3), key(110, 3)
	long0 := AppendPurge(nil, Purge{Start: 0, End: 1 << 22})
	o.fs.Txn = Txn{Ops: []Op{Put(long, long0)}}
	o.propose()
	o.c.txn(o.l, Txn{Ops: []Op{Put(lost, AppendPurge(nil, Purge{Start: 0, End: 1}))}}, 99)
	o.c.settle()
	moved := func() bool {
		var sc ScanResult
		if o.c.n[o.l].s.Scan(long, after(long), 1, &sc) != nil {
			t.Fatal("scan")
		}
		return len(sc.KVs) == 0 || string(sc.KVs[0].Value) != string(long0)
	}
	for i := range uint64(400) {
		o.fs.Txn = Txn{Ops: []Op{Put(key(10+10*(i%2), 3+i), AppendPurge(nil, Purge{Start: 0, End: 1}))}}
		o.propose()
		call()
	}
	if !moved() {
		t.Errorf("the long entry got no turn in 400 purger calls while other slots were woken each call")
	}
	if !gone(lost) {
		t.Errorf("the entry whose wake was lost is pending 400 purger calls later while other slots were woken each call")
	}
}

// A woken entry behind a long one in its slot, with a short entry ahead of the long one, is
// removed within a few calls: the hinted run that stops at the long entry must not drop the
// slot's wake (TEST_DIR holds every file: a short entry, a long one, then fsx's truncate).
func TestAWokenEntryBehindALongOneIsPurgedWithinAFewCalls(t *testing.T) {
	const slots = 4096
	o, call, gone := slotsOwner(t, slots)
	key := func(ino uint64) []byte {
		return mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: slots / 4 << SeqBits, Tag: SlotPurge, ID: slots/4<<SeqBits | ino})
	}
	o.c.txn(o.l, Txn{Ops: []Op{Put(key(4), AppendPurge(nil, Purge{Start: 0, End: 1 << 22}))}}, 99)
	o.c.settle()
	o.fs.Txn = Txn{Ops: []Op{Put(key(3), AppendPurge(nil, Purge{Start: 0, End: 1}))}}
	o.propose()
	o.fs.Txn = Txn{Ops: []Op{Put(key(5), AppendPurge(nil, Purge{Start: 0, End: 1}))}}
	o.propose()
	for range 6 {
		if call(); gone(key(3)) && gone(key(5)) {
			return
		}
	}
	t.Fatalf("with %d slots, entries 3 gone %v, 5 gone %v, 6 purger calls after their Txns", slots, gone(key(3)), gone(key(5)))
}

// The purger's facts give its last whole pass: every slot with a key read once, and the time from its first read to
// its end, the length that pointed at #213 once the trunc213 author printed it.
func TestThePurgerGivesItsLastPassLength(t *testing.T) {
	const slots = 3 * purgeSeeks / 2
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	ops := []Op{putRecord(1, 1)}
	for s := uint64(1); s <= slots; s++ {
		ops = append(ops, Put(mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: s<<SeqBits | 1, Tag: InodeAttr}), []byte{1}))
	}
	c.txn(l, Txn{Ops: ops}, 1)
	c.settle()
	sv := NewServer()
	for range 3 {
		c.call(l, func(ctx *core.Context, out *Output) { purgeHeld(ctx, sv, c.n[l].s, out) })
		c.now += 1000
	}
	if n, took := sv.PurgerPass(c.n[l].s.group); n != slots || took != 1000 {
		t.Fatalf("the last pass read %d slots in %d µs, want %d slots over two calls 1 ms apart", n, took, slots)
	}
}
