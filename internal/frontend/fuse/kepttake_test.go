package fuse

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A successor takes from the area the entries its predecessor's generation counts, each with its bytes, and finds the others' places free:
// state in, an area with an entry of bytes, one of a size alone, one cleared, one of an older generation and one cut in its first write.
func TestASuccessorTakesTheEntriesThatCount(t *testing.T) {
	mem, k := testArea(16)
	set := func(ino uint64, bytes string, end uint64) fsclient.Entry {
		e := fsclient.Entry{Ino: ino, End: end}
		if bytes != "" {
			b, err := k.Alloc(core.BlockSize)
			if err != nil {
				t.Fatal(err)
			}
			copy(k.Bytes(b), bytes)
			e.Spans[0] = fsclient.Span{Buf: b, Size: core.BlockSize, Hi: uint64(len(bytes))}
		}
		if !k.Set(&e) {
			t.Fatal("the index is full")
		}
		return e
	}
	set(9, "old", 3)
	k.NewGeneration()
	set(2, "two", 3)
	gone := set(3, "three", 5)
	buf := gone.Spans[0].Buf
	k.Clear(&gone)
	k.Free(buf)
	set(4, "", 77)
	cut := set(5, "five", 4)
	at := int(cut.Index-1) * 2 * keptCopy
	binary.LittleEndian.PutUint64(k.index[at+keptCopy:], 0)

	next := NewKept(mem, k.Generation(), nil)
	es, unread := next.take()
	if unread || len(es) != 2 || es[0].Ino != 2 || es[1].Ino != 4 || es[1].End != 77 || es[1].Holds() {
		t.Fatalf("took %+v, unread %v", es, unread)
	}
	if got := string(next.Bytes(es[0].Spans[0].Buf)[:es[0].Spans[0].Hi]); got != "two" {
		t.Errorf("the taken buffer holds %q", got)
	}
	if len(next.free) != KeptFiles-2 || slices.Contains(next.free, es[0].Index) {
		t.Errorf("%d places are free", len(next.free))
	}
	es[1].End = 78
	next.Set(&es[1])
	if again, _ := NewKept(mem, k.Generation(), nil).take(); len(again) != 2 || again[1].End != 78 {
		t.Errorf("an entry the successor changed reads as %+v", again)
	}
}

// Entries only a fault leaves are told of, none taken for another's: two of one place, and one whose copies are both damaged.
func TestASuccessorTellsOfTheEntriesItCantTake(t *testing.T) {
	mem, k := testArea(16)
	b, _ := k.Alloc(core.BlockSize)
	first := fsclient.Entry{Ino: 2, End: 5, Spans: [fsclient.KeptSpans]fsclient.Span{{Buf: b, Size: core.BlockSize, Hi: 5}}}
	second := first
	second.Ino = 3
	k.Set(&first)
	k.Set(&second)
	es, unread := NewKept(mem, k.Generation(), nil).take()
	if unread || len(es) != 2 || es[0].Holds() == es[1].Holds() || min(es[0].End, es[1].End) != 0 {
		t.Errorf("two entries of one place read as %+v, unread %v", es, unread)
	}
	k.index[int(second.Index-1)*2*keptCopy+keptCopy+copyEnd]++
	if es, unread := NewKept(mem, k.Generation(), nil).take(); !unread || len(es) != 1 || es[0].Ino != 2 || !es[0].Holds() {
		t.Errorf("beside a damaged entry the area reads as %+v, unread %v", es, unread)
	}
}

// The area is given back only once its session was left and nothing of it is in use: neither a live session's idle area, nor one with a
// buffer a flush still sends, nor one with an entry under the new generation.
func TestAnAreaInUseIsNotGivenBack(t *testing.T) {
	_, k := testArea(4)
	punched := 0
	k.punch = func() error { punched++; return nil }
	gives := func(when string, want int) {
		t.Helper()
		if err := k.giveBack(); err != nil || punched != want {
			t.Errorf("%s: punched %d times, want %d (%v)", when, punched, want, err)
		}
	}
	gives("a live session's idle area", 0)
	k.NewGeneration()
	b, err := k.Alloc(core.BlockSize)
	if err != nil {
		t.Fatal(err)
	}
	gives("a buffer in use", 0)
	k.Free(b)
	e := fsclient.Entry{Ino: 2, End: 9}
	k.Set(&e)
	gives("an entry of the new session", 0)
	k.Clear(&e)
	gives("nothing left", 1)
	gives("given back already", 1)
}
