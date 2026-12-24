package fuse

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// The newer whole copy alone says what an entry holds: where it names bytes outside its buffer, the older one, whose buffer may
// be another file's by now, is no answer.
func TestAnEntryNeverFallsBackToTheCopyBefore(t *testing.T) {
	mem, k := testArea(64)
	b, err := k.Alloc(8192)
	if err != nil {
		t.Fatal(err)
	}
	e := fsclient.Entry{Ino: 9, Buf: b, Size: 8192, Base: 7, Hi: 99, End: 99}
	k.Set(&e)
	e.Hi = 3 * 8192
	k.Set(&e)
	if got, _, _, ok := decodeEntry(place(mem, 1), 64); ok {
		t.Fatalf("an entry whose newer copy names bytes past its buffer reads %+v", got)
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
