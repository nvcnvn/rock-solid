package meta

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// allocated is the chunks below 64 that a holds.
func allocated(a Attr) (s uint64) {
	for c := range uint64(64) {
		if a.Holds(c, c) {
			s |= 1 << c
		}
	}
	return s
}

// punched is the chunks below 64 that p punches.
func punched(p Purge) (s uint64) {
	for k := range p.Count() {
		s |= 1 << p.Chunk(k)
	}
	return s
}

// A raise never drops a chunk the attributes held, holds the write's, and keeps a hole the
// attributes had, so their stored value keeps its length (#285); a merged purge entry
// punches every chunk either entry did, and every entry and attribute with a hole survives its
// encoding.
func TestHolesKeepEveryChunkThatMayHoldData(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		a := Attr{AllocEnd: rng.Uint64N(20)}
		lo := rng.Uint64N(40)
		a.Raise(lo, lo+rng.Uint64N(3), rng.Uint64N(4))
		first := rng.Uint64N(50)
		last := first + rng.Uint64N(3)
		b := a
		b.Raise(first, last, rng.Uint64N(4))
		if was := allocated(a); allocated(b)&was != was || !b.Holds(first, last) || a.HoleLo < a.HoleHi && b.HoleLo >= b.HoleHi {
			t.Fatalf("%+v raised for %d…%d to %+v", a, first, last, b)
		}
		var back Attr
		if err := DecodeAttr(AppendAttr(nil, &b), &back); err != nil || back != b {
			t.Fatalf("attributes %+v came back %+v %v", b, back, err)
		}
		p := Purge{Start: rng.Uint64N(30) * core.ChunkSize / 2, End: b.AllocEnd, HoleLo: b.HoleLo, HoleHi: b.HoleHi}.trim()
		o := Attr{AllocEnd: rng.Uint64N(20)}
		lo = rng.Uint64N(40)
		o.Raise(lo, lo+rng.Uint64N(3), rng.Uint64N(4))
		q := Purge{Start: rng.Uint64N(30) * core.ChunkSize / 2, End: o.AllocEnd, HoleLo: o.HoleLo, HoleHi: o.HoleHi}.trim()
		m := p.Merge(q)
		if want := punched(p) | punched(q); punched(m)&want != want || m.trim() != m {
			t.Fatalf("%+v merged with %+v is %+v", p, q, m)
		}
		if k := rng.Uint64N(max(m.Count(), 1)); m.Count() > 0 && punched(m.From(k)) != punched(m)>>m.Chunk(k)<<m.Chunk(k) {
			t.Fatalf("%+v from punch %d is %+v", m, k, m.From(k))
		}
		if back, err := DecodePurge(AppendPurge(nil, m)); m.Count() > 0 && (err != nil || back != m) {
			t.Fatalf("purge entry %+v came back %+v %v", m, back, err)
		}
	}
}

// oldRaise is Raise as releases before #285 run it, which a mixed-version cluster applies to the
// same attributes.
func oldRaise(a *Attr, first, last, step uint64) {
	gaps := [3]span{{a.AllocEnd, first}}
	if a.HoleLo < a.HoleHi {
		gaps[1], gaps[2] = span{a.HoleLo, min(a.HoleHi, first)}, span{max(a.HoleLo, last+1), a.HoleHi}
	}
	if last >= a.AllocEnd {
		a.AllocEnd = max(last+1, a.AllocEnd+step)
	}
	a.HoleLo, a.HoleHi = widest(gaps[:])
}

// Over chains of raises, by this release and an older one, and truncates, every chunk written
// stays in the allocation, the attributes survive their encoding, and an unlink's purge entry
// punches exactly the allocation.
func TestChainedRaisesAndCutsKeepEveryWrittenChunk(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		a, data := Attr{AllocEnd: 1}, uint64(0)
		for range 12 {
			switch first := rng.Uint64N(40); rng.Uint64N(3) {
			case 0:
				end := rng.Uint64N(a.AllocEnd + 1)
				a.cut(end)
				data &= 1<<end - 1
			default:
				last := first + rng.Uint64N(3)
				if rng.Uint64N(2) == 0 {
					oldRaise(&a, first, last, rng.Uint64N(4))
				} else {
					a.Raise(first, last, rng.Uint64N(4))
				}
				data |= (1<<(last-first+1) - 1) << first
			}
			if allocated(a)&data != data || a.AllocEnd >= 64 {
				t.Fatalf("%+v holds %b, chunks written %b", a, allocated(a), data)
			}
			var back Attr
			if err := DecodeAttr(AppendAttr(nil, &a), &back); err != nil || back != a {
				t.Fatalf("attributes %+v came back %+v %v", a, back, err)
			}
			if p := (Purge{0, a.AllocEnd, a.HoleLo, a.HoleHi}).trim(); punched(p) != allocated(a) {
				t.Fatalf("%+v: an unlink punches %b, the allocation is %b", a, punched(p), allocated(a))
			}
		}
	}
}

// A file written at chunks 0, 2 and 1 keeps its filled hole on chunk 3, past its data, and a write
// at chunk 5 then holds no chunk the writes did not reach: the hole at alloc_end joins the gap.
func TestAFilledHoleAddsNoChunkALaterRaiseHolds(t *testing.T) {
	a := Attr{AllocEnd: 1}
	for _, c := range []uint64{2, 1, 5} {
		a.Raise(c, c, 1)
	}
	if got, want := allocated(a), uint64(0b100111); got != want {
		t.Fatalf("chunks held %b, want %b: %+v", got, want, a)
	}
}

// A truncate into the hole of a file whose earlier truncate's purge is pending merges the two
// entries; the merged entry punches no chunk the file's hole still holds. Its first punch, from
// the new size's byte in its chunk, writes that chunk, so one in the hole would be a chunk the
// file's later purges step over: after an unlink, a chunk of a deleted inode that stays for good.
func TestAMergedTruncateEntryPunchesNoChunkOfTheFilesHole(t *testing.T) {
	for _, tc := range []struct {
		written    uint64
		cut1, cut2 uint64
	}{
		{4, core.ChunkSize + 3*core.ChunkSize/4, core.ChunkSize + core.ChunkSize/4},
		{12, 5*core.ChunkSize + core.ChunkSize/2, 2*core.ChunkSize + core.ChunkSize/2},
	} {
		a := Attr{Mode: ModeFile | 0o644, Nlink: 1, Size: (tc.written + 1) * core.ChunkSize, AllocEnd: 1}
		a.Raise(tc.written, tc.written, 1)
		b, c := a, a
		b.Size, c.Size = tc.cut1, tc.cut2
		f := FS{Volume: 1}
		if err := f.Truncate(5, &a, &b, nil); err != nil {
			t.Fatal(err)
		}
		pending := putPurge(t, &f, 5)
		b.cut(Chunks(b.Size))
		c.cut(Chunks(c.Size))
		if err := f.Truncate(5, &b, &c, &pending); err != nil {
			t.Fatal(err)
		}
		m := putPurge(t, &f, 5)
		for k := range m.Count() {
			if ch := m.Chunk(k); ch >= c.HoleLo && ch < c.HoleHi {
				t.Errorf("wrote chunk %d, cut to %d then %d: the file %+v and the merged entry %+v punches chunk %d of its hole", tc.written, tc.cut1, tc.cut2, c, m, ch)
			}
		}
	}
}

// A file written at chunks 5, 2 and 1 has the hole [0, 1); a truncate into chunk 1 puts an entry
// the purger runs up to chunk 5 and records as progress. A truncate into chunk 0, the hole, while
// that entry is pending merges the two: chunks 2 to 4 lie between them, a wider gap than the hole.
// The merged entry punches no chunk of the file's hole, since a punch from the size's byte in a
// chunk that holds nothing writes a block there that the unlink's entry later steps over.
func TestAMergedEntryPastAProgressedOnePunchesNoChunkOfTheFilesHole(t *testing.T) {
	a := Attr{Mode: ModeFile | 0o644, Nlink: 1, Size: 6 * core.ChunkSize}
	for _, c := range []uint64{5, 2, 1} {
		a.Raise(c, c, 1)
	}
	b := a
	b.Size = core.ChunkSize + core.ChunkSize/512
	f := FS{Volume: 1}
	if err := f.Truncate(5, &a, &b, nil); err != nil {
		t.Fatal(err)
	}
	pending := putPurge(t, &f, 5).From(4)
	b.cut(Chunks(b.Size))
	c := b
	c.Size = core.ChunkSize / 4
	if err := f.Truncate(5, &b, &c, &pending); err != nil {
		t.Fatal(err)
	}
	c.cut(Chunks(c.Size))
	m := putPurge(t, &f, 5)
	for k := range m.Count() {
		if ch := m.Chunk(k); ch >= c.HoleLo && ch < c.HoleHi {
			t.Errorf("the file %+v, its pending entry %+v: the merged entry %+v punches chunk %d of its hole", c, pending, m, ch)
		}
	}
}

// putPurge is the entry f's Txn puts for inode ino of volume 1.
func putPurge(t *testing.T, f *FS, ino uint64) Purge {
	k := purgeKey(nil, 1, ino)
	for _, op := range f.Txn.Ops {
		if op.Kind == OpPut && bytes.Equal(op.Key, k) {
			p, err := DecodePurge(op.Value)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
	}
	t.Fatalf("no purge entry in %+v", f.Txn.Ops)
	return Purge{}
}
