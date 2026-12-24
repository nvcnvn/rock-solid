package meta

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// putsPurge is the purge entry f's Txn leaves inode ino of volume 1, whose entry was pending. It fails unless the entry
// names space and reads back as it was written.
func putsPurge(t *testing.T, ops []Op, ino uint64, pending *Purge) *Purge {
	t.Helper()
	k := purgeKey(nil, 1, ino)
	for _, op := range ops {
		if op.Kind == OpPut && bytes.Equal(op.Key, k) {
			p, err := DecodePurge(op.Value)
			if err != nil || p.Count() == 0 || !bytes.Equal(AppendPurge(nil, p), op.Value) {
				t.Fatalf("the entry %x is put, which reads as %+v, %v", op.Value, p, err)
			}
			return &p
		}
	}
	return pending
}

// Whatever a file was raised, cut, settled, purged in part or unlinked from, each purge entry put for it can be read
// and names space.
func TestEveryPurgeEntryPutCanBeRead(t *testing.T) {
	rng := rand.New(rand.NewPCG(501, 1))
	const ino = 5
	sizes := func() uint64 {
		return rng.Uint64N(12)*core.ChunkSize + []uint64{0, 0, 1, core.ChunkSize / 2, core.ChunkSize - 1}[rng.IntN(5)]
	}
	settled, refused := 0, 0
	for range 5000 {
		f := FS{Volume: 1}
		a := Attr{Mode: ModeFile, Nlink: 1, AllocEnd: rng.Uint64N(2)}
		var pending *Purge
		for range 12 {
			b := a
			switch op := rng.IntN(6); {
			case op == 0 && pending == nil:
				first := rng.Uint64N(12)
				b.Raise(first, first+rng.Uint64N(2), rng.Uint64N(4))
				a = b
			case op == 1:
				if b.Size = sizes(); b.Size > a.Size && pending != nil {
					continue
				}
				if err := f.Truncate(ino, &a, &b, pending); err != nil {
					t.Fatal(err)
				}
				pending, a = putsPurge(t, f.Txn.Ops, ino, pending), b
			case op == 2 && pending == nil:
				if err := f.Settle(ino, &a, 7); errors.Is(err, ErrSettled) {
					refused++
				} else if err != nil {
					t.Fatal(err)
				} else if pending = putsPurge(t, f.Txn.Ops, ino, nil); pending == nil || !pending.Settles {
					t.Fatalf("a settle of %+v left the entry %+v", a, pending)
				} else {
					settled++
				}
			case op == 3 && pending != nil:
				work := *pending
				if work.Settles {
					work = work.past(sizes())
				}
				if n := work.Count(); n > 0 {
					ops := []Op{Put(purgeKey(nil, 1, ino), AppendPurge(nil, work.From(rng.Uint64N(n))))}
					pending = putsPurge(t, ops, ino, nil)
				}
			case op == 4:
				pending = nil
			case op == 5 && rng.IntN(4) == 0:
				if err := f.Free(ino, &a, pending); err != nil {
					t.Fatal(err)
				}
				putsPurge(t, f.Txn.Ops, ino, pending)
			}
		}
	}
	if settled == 0 || refused == 0 {
		t.Fatalf("%d settles put an entry and %d found nothing to settle", settled, refused)
	}
}

// A truncate to nothing takes every chunk a call looked at before it settles the file: the settle puts no entry.
// Planted (settlesEmpty), it puts one that names no space (neg-settle-empty).
func TestASettleOfAFileWithNoChunkPastItsSizePutsNoEntry(t *testing.T) {
	for _, a := range []Attr{{}, {Size: core.ChunkSize, AllocEnd: 1}, {Size: 3 * core.ChunkSize, AllocEnd: 1},
		{Size: core.ChunkSize + 5, AllocEnd: 4, HoleLo: 1, HoleHi: 4}} {
		for _, planted := range []bool{false, true} {
			f := FS{Volume: 1, settlesEmpty: planted}
			err := f.Settle(5, &a, 7)
			if put := err == nil && putPurge(t, &f, 5).Count() == 0; put != planted || !planted && !errors.Is(err, ErrSettled) {
				t.Errorf("planted %v, %+v: an entry that names no space is put: %v, %v", planted, a, put, err)
			}
		}
	}
}

// emptySettles are the entries that releases before #501's fix put for a file cut to nothing under a settle.
var emptySettles = []Purge{{Settles: true}, {Start: 3 * core.ChunkSize, End: 1, Settles: true},
	{Start: core.ChunkSize, End: 4, HoleLo: 1, HoleHi: 4, Settles: true}}

// An entry that names no space goes from the list once the file's mounts answered its drain, with no punch.
func TestAnEntryThatNamesNoSpaceLeavesTheList(t *testing.T) {
	for _, e := range emptySettles {
		o := newOwner(t, regPlants{})
		o.table(chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Nodes: []uint32{3, 4}})
		o.reg(RegOpen, 1)
		o.c.txn(o.l, Txn{Ops: []Op{Put(mustKey(purgeOf(regFile)), AppendPurge(nil, e))}}, 3)
		o.c.settle()
		o.purge()
		if !o.has(purgeOf(regFile)) {
			t.Fatalf("%+v: the entry went before its drain", e)
		}
		o.drainedAt(1, 5000)
		if ps := o.run(); len(ps) != 0 {
			t.Fatalf("%+v: the purger sent %+v", e, ps)
		}
		if o.sv.BadPurges != 0 {
			t.Fatalf("%+v: the purger could not read the entry", e)
		}
	}
}

// An unlink and a truncate of a file with such an entry go through, and what they cut is on the list.
func TestAFileWithAnEntryThatNamesNoSpaceIsCutAndFreed(t *testing.T) {
	for _, e := range emptySettles {
		a := Attr{Mode: ModeFile, Size: e.Start, AllocEnd: e.End, HoleLo: e.HoleLo, HoleHi: e.HoleHi}
		f, b := FS{Volume: 1}, a
		if b.Size = 0; a.Size > 0 {
			if err := f.Truncate(5, &a, &b, &e); err != nil {
				t.Fatal(err)
			}
			if p := putsPurge(t, f.Txn.Ops, 5, nil); p == nil || p.Settles || p.Start != 0 || p.Chunk(0) != 0 {
				t.Fatalf("%+v: a truncate to 0 of %+v leaves the entry %+v", e, a, p)
			}
		}
		if err := f.Free(5, &a, &e); err != nil {
			t.Fatal(err)
		}
		if p := putsPurge(t, f.Txn.Ops, 5, nil); (p == nil) != (a.Allocated(0).Count() == 0) || p != nil && p.Settles {
			t.Fatalf("%+v: the unlink of %+v leaves the entry %+v", e, a, p)
		}
	}
}
