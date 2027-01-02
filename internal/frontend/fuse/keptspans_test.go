package fuse

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A copy whose spans do not each fit a chunk of their own, their buffer and the area holds no entry, though its checksum is right.
func TestSpansThatDoNotFitAreNoEntry(t *testing.T) {
	span := func(chunk, at, base, hi, slot, size int) fsclient.Span {
		s := uint64(chunk) * core.ChunkSize
		return fsclient.Span{Buf: core.IOBuf{Slot: uint32(slot)}, Size: uint32(size), At: s + uint64(at), Base: s + uint64(base), Hi: s + uint64(hi)}
	}
	good := span(0, 0, 0, 100, 0, 4096)
	for name, c := range map[string]struct {
		spans [fsclient.KeptSpans]fsclient.Span
		ok    bool
	}{
		"three chunks":                 {[3]fsclient.Span{good, span(2, 4096, 5000, 8192, 1, 4096), span(1, 0, 0, 1, 2, 4096)}, true},
		"one after none":               {[3]fsclient.Span{{}, span(1, 0, 0, 100, 0, 4096)}, false},
		"two of one chunk":             {[3]fsclient.Span{good, span(0, 4096, 4096, 8192, 1, 4096)}, false},
		"past its chunk":               {[3]fsclient.Span{span(0, core.ChunkSize-4096, core.ChunkSize-10, core.ChunkSize+10, 0, 8192)}, false},
		"bytes before its buffer":      {[3]fsclient.Span{span(0, 4096, 100, 5000, 0, 8192)}, false},
		"bytes past its buffer":        {[3]fsclient.Span{span(0, 0, 0, 4097, 0, 4096)}, false},
		"no bytes":                     {[3]fsclient.Span{span(0, 0, 10, 10, 0, 4096)}, false},
		"a buffer past the area's end": {[3]fsclient.Span{span(0, 0, 0, 100, 63, 8192)}, false},
	} {
		var b [copyLen]byte
		e := fsclient.Entry{Ino: 2, End: 1, Spans: c.spans}
		encodeCopy(&b, &e, 1, 1)
		if _, _, ok := decodeCopy(b[:], 64); ok != c.ok {
			t.Errorf("%s: read as an entry: %v", name, ok)
		}
	}
}

// Of an entry whose third buffer's place another holds, the successor takes none, and gives the first two back.
func TestAnEntryWithOneBufferTakenGivesTheOthersBack(t *testing.T) {
	mem, k := testArea(64)
	var bufs [4]core.IOBuf
	for i := range bufs {
		var err error
		if bufs[i], err = k.Alloc(core.BlockSize); err != nil {
			t.Fatal(err)
		}
	}
	span := func(chunk uint64, b core.IOBuf) fsclient.Span {
		at := chunk * core.ChunkSize
		return fsclient.Span{Buf: b, Size: core.BlockSize, At: at, Base: at, Hi: at + 5}
	}
	first := fsclient.Entry{Ino: 2, End: 5, Spans: [3]fsclient.Span{span(0, bufs[2])}}
	second := fsclient.Entry{Ino: 3, End: 5, Spans: [3]fsclient.Span{span(0, bufs[0]), span(1, bufs[1]), span(2, bufs[2])}}
	// The area is read from its last place to its first.
	k.Set(&second)
	k.Set(&first)
	next := NewKept(mem, k.Generation(), nil)
	es, _ := next.take()
	held := 0
	for _, e := range es {
		for _, s := range e.Spans {
			if s.Buf != core.NoBuf {
				held++
			}
		}
	}
	if next.Live() != held {
		t.Errorf("%d buffers are taken, the entries name %d: %+v", next.Live(), held, es)
	}
}
