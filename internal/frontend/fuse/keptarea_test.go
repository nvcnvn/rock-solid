package fuse

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

func testArea(blocks int) ([]byte, *Kept) {
	mem := make([]byte, KeptSize(blocks*core.BlockSize))
	return mem, NewKept(mem, 5, func() error { return nil })
}

func place(mem []byte, i uint32) []byte {
	return mem[keptIndex+(int(i)-1)*2*keptCopy:][:2*keptCopy]
}

// An entry set again and again reads back as last set, and one cleared as no file's, its place the next file's.
func TestAnEntryReadsBackAsLastSet(t *testing.T) {
	mem, k := testArea(64)
	b, err := k.Alloc(8192)
	if err != nil {
		t.Fatal(err)
	}
	e := fsclient.Entry{Ino: 9, End: 1 << 30, Ctime: -3, Shift: 12, Spans: [fsclient.KeptSpans]fsclient.Span{{Buf: b, Size: 8192, At: core.ChunkSize, Base: core.ChunkSize + 7, Hi: core.ChunkSize + 99}}}
	for i := range 5 {
		if e.Spans[0].Hi++; i == 2 || i == 3 {
			n, err := k.Alloc(4096)
			if err != nil {
				t.Fatal(err)
			}
			// The largest file's last chunk, up to its end, from a block inside it, is the most a span's fields hold.
			at := uint64(maxFile - core.BlockSize*(i-1))
			e.Spans[i-1] = fsclient.Span{Buf: n, Size: 4096, At: at - uint64(3-i)*core.ChunkSize, Base: at - uint64(3-i)*core.ChunkSize + 5, Hi: at - uint64(3-i)*core.ChunkSize + core.BlockSize}
		}
		if !k.Set(&e) || e.Index != 1 {
			t.Fatalf("set %d failed, or took place %d", i, e.Index)
		}
		got, gen, number, ok := decodeEntry(place(mem, 1), 64)
		want := e
		want.Index = 0
		for j := range want.Spans {
			want.Spans[j].Buf.Gen = 0
		}
		if !ok || got != want || gen != 5 || number != uint64(i+1) {
			t.Fatalf("set %d reads back %+v of generation %d, number %d, %t", i, got, gen, number, ok)
		}
	}
	k.Clear(&e)
	if got, _, _, ok := decodeEntry(place(mem, 1), 64); !ok || got != (fsclient.Entry{}) || e.Index != 0 {
		t.Fatalf("a cleared entry reads back %+v, %t, its place %d", got, ok, e.Index)
	}
	other := fsclient.Entry{Ino: 10, End: 5}
	if !k.Set(&other) || other.Index != 1 {
		t.Fatalf("the next file took place %d", other.Index)
	}
	if got, _, number, _ := decodeEntry(place(mem, 1), 64); got.Ino != 10 || number != 7 {
		t.Fatalf("the place reads back %+v, number %d", got, number)
	}
}

// An entry set before a session was left carries the generation of then, and one set or cleared since the new one, which
// is above it: a state that names the new one counts only those.
func TestANewGenerationVoidsTheEntriesBeforeIt(t *testing.T) {
	mem := make([]byte, KeptSize(8*core.BlockSize))
	k := NewKept(mem, 40, func() error { return nil })
	old, since := fsclient.Entry{Ino: 5, End: 100}, fsclient.Entry{Ino: 6, End: 200}
	k.Set(&old)
	k.NewGeneration()
	k.Set(&since)
	at := func(i uint32) (fsclient.Entry, uint64) {
		e, gen, _, ok := decodeEntry(mem[keptIndex+uint64(i-1)*2*keptCopy:][:2*keptCopy], 8)
		if !ok {
			t.Fatalf("entry %d is not whole", i)
		}
		return e, gen
	}
	if _, gen := at(old.Index); gen != 40 || k.Generation() != 41 {
		t.Errorf("the entry of before counts under %d, and the next state names %d", gen, k.Generation())
	}
	if e, gen := at(since.Index); gen != 41 || e.Ino != 6 {
		t.Errorf("the entry set since is %+v under %d", e, gen)
	}
	place := old.Index
	k.Clear(&old)
	if e, gen := at(place); gen != 41 || e.Ino != 0 {
		t.Errorf("the entry cleared since is %+v under %d", e, gen)
	}
}

// The index refuses the file past its bound, and takes it once another's entry is cleared.
func TestAFullIndexRefusesTheNextFile(t *testing.T) {
	_, k := testArea(1)
	es := make([]fsclient.Entry, KeptFiles+1)
	for i := range es {
		es[i] = fsclient.Entry{Ino: uint64(i + 1), End: 1}
		if ok := k.Set(&es[i]); ok != (i < KeptFiles) {
			t.Fatalf("file %d: set %t", i, ok)
		}
	}
	k.Clear(&es[70])
	if !k.Set(&es[KeptFiles]) || es[KeptFiles].Index != 71 {
		t.Fatalf("the freed place was not taken: %d", es[KeptFiles].Index)
	}
}

// A crash that cuts an entry's store at any byte leaves the entry as it was before, set or cleared. The copy half stored is the
// older one by its number, which one store changes at the end, so that nothing rests on its checksum alone.
func TestACutEntryLeavesTheLastWholeOne(t *testing.T) {
	first := fsclient.Entry{Ino: 9, End: 1 << 20, Ctime: 1, Shift: 4}
	for name, second := range map[string]fsclient.Entry{"set again": {Ino: 9, End: 2 << 20, Ctime: 2}, "cleared": {}} {
		mem, k := testArea(1)
		e := first
		k.Set(&e)
		k.put(e.Index, &fsclient.Entry{Ino: 9, End: 7})
		k.put(e.Index, &first)
		before := slices.Clone(place(mem, 1))
		k.put(e.Index, &second)
		after := slices.Clone(place(mem, 1))
		at := 0
		if slices.Equal(before[:keptCopy], after[:keptCopy]) {
			at = keptCopy
		}
		var stores [][2]int
		for _, w := range copyWrites {
			step := 1
			if w.from == copyNumber {
				step = copyGen
			}
			for i := w.from; i < w.to; i += step {
				stores = append(stores, [2]int{at + i, at + i + step})
			}
		}
		b := slices.Clone(before)
		for cut, s := range stores {
			if got, _, _, ok := decodeEntry(b, 1); !ok || got != first && got != second || !slices.Equal(b, after) && got != first {
				t.Fatalf("%s: a store cut after %d stores reads %+v, %t", name, cut, got, ok)
			}
			if half, whole := binary.LittleEndian.Uint64(b[at:]), binary.LittleEndian.Uint64(b[keptCopy-at:]); half >= whole {
				t.Fatalf("%s: a store cut after %d stores leaves number %d beside the whole copy's %d", name, cut, half, whole)
			}
			copy(b[s[0]:s[1]], after[s[0]:s[1]])
		}
		if got, _, _, ok := decodeEntry(b, 1); !ok || got != second {
			t.Fatalf("%s: the whole store reads %+v, %t", name, got, ok)
		}
	}
}

// The newer whole copy alone says what an entry holds: where it names bytes outside its buffer, the older one, whose buffer may
// be another file's by now, is no answer.
func TestAnEntryNeverFallsBackToTheCopyBefore(t *testing.T) {
	mem, k := testArea(64)
	b, err := k.Alloc(8192)
	if err != nil {
		t.Fatal(err)
	}
	e := fsclient.Entry{Ino: 9, End: 99, Spans: [fsclient.KeptSpans]fsclient.Span{{Buf: b, Size: 8192, Base: 7, Hi: 99}}}
	k.Set(&e)
	e.Spans[0].Hi = 3 * 8192
	k.Set(&e)
	if got, _, _, ok := decodeEntry(place(mem, 1), 64); ok {
		t.Fatalf("an entry whose newer copy names bytes past its buffer reads %+v", got)
	}
}

// No entry read names bytes outside its buffer, one chunk, the area or the largest file, nor a number of the other
// copy's place, whatever the memory holds: the fuzzer's fields get the checksum that a whole copy has.
func FuzzKeptEntry(f *testing.F) {
	const blocks = 64
	mem, k := testArea(blocks)
	e := fsclient.Entry{Ino: 9, End: 9000, Ctime: 5, Spans: [fsclient.KeptSpans]fsclient.Span{{Buf: core.IOBuf{Slot: 3}, Size: 8192, At: 4096, Base: 4100, Hi: 9000}, {Buf: core.IOBuf{Slot: 9}, Size: 4096, At: core.ChunkSize, Base: core.ChunkSize, Hi: core.ChunkSize + 8}}}
	k.Set(&e)
	f.Add(slices.Clone(place(mem, 1)), true)
	k.Set(&e)
	f.Add(slices.Clone(place(mem, 1)), false)
	k.Clear(&e)
	f.Add(slices.Clone(place(mem, 1)), true)
	f.Fuzz(func(t *testing.T, b []byte, sum bool) {
		b = append(slices.Clone(b), make([]byte, 2*keptCopy)...)[:2*keptCopy]
		if sum {
			for _, c := range [][]byte{b[:keptCopy], b[keptCopy:]} {
				binary.LittleEndian.PutUint32(c[copySum:], core.CRC32C(c[:copySum]))
			}
		}
		e, gen, number, ok := decodeEntry(b, blocks)
		if !ok {
			return
		}
		switch {
		case number == 0:
			t.Fatal("an entry of number 0")
		case e.Ino == 0 && e != fsclient.Entry{}, e.End > maxFile:
			t.Fatalf("%+v", e)
		}
		for i, s := range e.Spans {
			run := uint64(s.Size / core.BlockSize)
			if run == 0 && s != (fsclient.Span{}) || run != 0 && (s.Base >= s.Hi || s.At > s.Base || s.Hi-s.At > uint64(s.Size) || s.Hi > maxFile || uint64(s.Buf.Slot)+run > blocks || s.Base/core.ChunkSize != (s.Hi-1)/core.ChunkSize) {
				t.Fatalf("%+v", e)
			}
			for _, o := range e.Spans[:i] {
				if run != 0 && (o.Size == 0 || o.Base/core.ChunkSize == s.Base/core.ChunkSize) {
					t.Fatalf("%+v", e)
				}
			}
		}
		var c [copyLen]byte
		encodeCopy(&c, &e, gen, number)
		if again, g, whole := decodeCopy(c[:], blocks); !whole || again != e || g != gen {
			t.Fatalf("%+v encodes to %+v", e, again)
		}
	})
}

// keptState is a state that names a generation, of n handles with every mark, and what else a state can end with.
func keptState(seq uint64, n int, more bool) State {
	st := State{Seq: seq, Session: 7, Generation: 100 + seq, Pool: 3, Handles: make([]fsclient.Handle, n)}
	for i := range st.Handles {
		st.Handles[i] = fsclient.Handle{Fh: uint64(i + 1), Ino: 9, Lost: i%4 != 0, Untold: i%2 != 0, Unkept: i%4 > 1, ODirect: i%3 != 0, Undoes: i%3 > 1, ReadOnly: i%5 > 2, Gone: i%7 > 3}
	}
	if more {
		st.Unreported = []fsclient.Unreported{{Ino: 9}, {Ino: 11, Fh: 3}}
		st.Sleep = fsclient.Sleep{Slept: 9, Known: true}
		st.Appends = []fsclient.Append{{Unique: 12, Offset: 4096}}
	}
	return st
}

func sameKept(a, b *State) bool {
	return a.Seq == b.Seq && a.Generation == b.Generation && a.Pool == b.Pool && slices.Equal(a.Handles, b.Handles) && slices.Equal(a.Unreported, b.Unreported) && slices.Equal(a.Appends, b.Appends) && a.Sleep == b.Sleep
}

// A state write a crash cuts at any byte leaves a whole state that names its generation, with every handle's marks: the
// one before or the new one, never one whose entries would all be void.
func TestACutStateWriteVoidsNoBuffer(t *testing.T) {
	for _, more := range []bool{false, true} {
		oldest, older, newer := keptState(3, 9, !more), keptState(4, 5, more), keptState(5, 3, more)
		b := AppendState(nil, &newer)
		fd := tempState(t)
		for cut := range len(b) + 1 {
			for _, st := range []*State{&oldest, &older} {
				if err := pwriteState(fd, AppendState(nil, st), int64(st.Seq%2)*stateSlot); err != nil {
					t.Fatal(err)
				}
			}
			left := cut
			for _, w := range stateWrites(b) {
				n := min(left, w.to-w.from)
				if _, err := unix.Pwrite(fd, b[w.from:w.from+n], stateSlot+int64(w.from)); err != nil {
					t.Fatal(err)
				}
				left -= n
			}
			want := &older
			if cut == len(b) {
				want = &newer
			}
			if got, err := ReadState(fd); err != nil || !sameKept(&got, want) {
				t.Fatalf("a write cut after %d of %d bytes: %+v, %v", cut, len(b), got, err)
			}
		}
	}
}

// A state that names no generation, as one of the release before, takes none from what a longer one left behind
// it in the slot.
func TestAStateWithoutAGenerationTakesNoneFromItsSlot(t *testing.T) {
	fd := tempState(t)
	kept, plain := keptState(4, 5, true), keptState(6, 5, true)
	plain.Generation = 0
	for _, st := range []*State{&kept, &plain} {
		if err := pwriteState(fd, AppendState(nil, st), 0); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := ReadState(fd); err != nil || got.Seq != 6 || got.Generation != 0 {
		t.Fatalf("read back state %d of generation %d, %v", got.Seq, got.Generation, err)
	}
}

// A state of a later layout of the kept area names no generation to this release, which can't read its entries.
func TestALaterLayoutNamesNoGeneration(t *testing.T) {
	st := keptState(4, 3, true)
	b := AppendState(nil, &st)
	off := len(b) - 4 - len(st.Handles) - keptHead
	if binary.LittleEndian.Uint32(b[off:]) != keptLead {
		t.Fatal("the tail is not where the test looks")
	}
	binary.LittleEndian.PutUint32(b[off+12:], keptLayout+1)
	binary.LittleEndian.PutUint32(b[len(b)-4:], core.CRC32C(b[stateEnd(b):len(b)-4]))
	if got, err := DecodeState(b); err != nil || got.Seq != 4 || got.Generation != 0 {
		t.Fatalf("read back state %d of generation %d, %v", got.Seq, got.Generation, err)
	}
}

// BenchmarkSetEntry is the cost an entry adds to each buffered write.
func BenchmarkSetEntry(b *testing.B) {
	_, k := testArea(64)
	es := make([]fsclient.Entry, 512)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range es {
		es[i] = fsclient.Entry{Ino: r.Uint64(), End: 1}
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		e := &es[i%len(es)]
		e.End++
		k.Set(e)
		i++
	}
}
