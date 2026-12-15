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
