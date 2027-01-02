package fuse

import (
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// The kept area lies behind the state memfd's two slots (docs/design/kept-buffers.md, "The memory"): a
// block for its header, which counts the starts that ended early once a host restarts daemons at once,
// an index of KeptFiles entries of two copies each, and the buffers.
const (
	keptAt     = 2 * stateSlot
	keptLayout = 2
	// KeptFiles is the most files whose unsaved writes a daemon's crash spares.
	KeptFiles = 8192
	keptCopy  = 128
	keptIndex = core.BlockSize
	keptData  = keptIndex + KeptFiles*2*keptCopy
)

// The fields of an entry's copy, all under the CRC-32C that ends it.
const (
	copyNumber = 0
	copyGen    = 8
	copyIno    = 16
	copyEnd    = 24
	copyCtime  = 32
	copyShift  = 40
	copySpans  = 48
	// A span is five words of 32 bits: its chunk, its base and its end in that, its buffer's slot, and, 16 bits each, the blocks
	// of the chunk before the buffer and those in it.
	spanLen = 20
	copySum = copySpans + fsclient.KeptSpans*spanLen
	copyLen = copySum + 4
)

// KeptSize is the bytes of a kept area with buffers bytes for the buffers.
func KeptSize(buffers int) int { return keptData + buffers }

// Kept is a mount's kept area: its buffers' pool and its index (fsclient.Kept). One daemon writes it, on
// one loop.
type Kept struct {
	*core.Pool
	index []byte
	// numbers is each entry's last number, and free the places no file has, the lowest last.
	numbers    []uint64
	free       []uint32
	generation uint64
	state      func() error
	// punch gives the area's memory back, nil where nobody can, once it is dropped and empty (flushed).
	punch   func() error
	dropped bool
	// scratch is the copy put makes, here as the checksum would move one of its own to the heap.
	scratch [copyLen]byte
}

// NewKept is the kept area of a new mount in mem, all zero and at a block's boundary, whose entries count
// under generation; state writes the mount's state.
func NewKept(mem []byte, generation uint64, state func() error) *Kept {
	if len(mem) < keptData+core.BlockSize || uintptr(unsafe.Pointer(&mem[0]))%8 != 0 {
		panic(fmt.Sprintf("fuse: a kept area of %d bytes at %p", len(mem), &mem[0]))
	}
	k := &Kept{Pool: core.NewPool([][]byte{mem[keptData:]}, 0), index: mem[keptIndex:keptData], numbers: make([]uint64, KeptFiles),
		free: make([]uint32, KeptFiles), generation: generation, state: state}
	for i := range k.free {
		k.free[i] = uint32(KeptFiles - i)
	}
	return k
}

// Set is fsclient.Kept's.
func (k *Kept) Set(e *fsclient.Entry) bool {
	if e.Index == 0 {
		if len(k.free) == 0 {
			return false
		}
		e.Index, k.free = k.free[len(k.free)-1], k.free[:len(k.free)-1]
	}
	k.put(e.Index, e)
	return true
}

// Clear is fsclient.Kept's.
func (k *Kept) Clear(e *fsclient.Entry) {
	if e.Index == 0 {
		return
	}
	k.put(e.Index, &noEntry)
	k.free = append(k.free, e.Index)
	e.Index = 0
}

var noEntry fsclient.Entry

// WriteState is fsclient.Kept's.
func (k *Kept) WriteState() error { return k.state() }

// NewGeneration is fsclient.Kept's: one more than the last. A daemon that makes the area draws its start time in
// microseconds, and none leaves a session once a microsecond, so that stays below every later start's.
func (k *Kept) NewGeneration() { k.generation, k.dropped = k.generation+1, true }

// giveBack punches the area once what its session left is out of it, at the end of a pass: its entries are void and no
// buffer is in use. An entry's next copy goes on from its last number, beside a copy never written.
func (k *Kept) giveBack() error {
	if !k.dropped || k.punch == nil || k.Live() != 0 || len(k.free) != KeptFiles {
		return nil
	}
	k.dropped = false
	return k.punch()
}

// take is the entries of the area that count under its generation, their buffers taken at their places, one with neither
// bytes nor an end where another has its place already, and whether one can't be read: k is new, over the area as a
// predecessor left it. A place whose only copy was cut in its first write holds no entry: its number, stored last, is 0.
func (k *Kept) take() (es []fsclient.Entry, unread bool) {
	k.free = k.free[:0]
	for i := uint32(KeptFiles); i > 0; i-- {
		b := k.index[int(i-1)*2*keptCopy:][:2*keptCopy]
		e, generation, number, ok := decodeEntry(b, uint32(k.Size()/core.BlockSize))
		k.numbers[i-1] = max(binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[keptCopy:]))
		unread = unread || !ok && k.numbers[i-1] != 0
		if !ok || e.Ino == 0 || generation != k.generation {
			k.free = append(k.free, i)
			continue
		}
		k.numbers[i-1], e.Index = number, i
		for j := range e.Spans {
			if s := &e.Spans[j]; s.Size != 0 {
				if s.Buf, ok = k.AllocAt(s.Buf.Slot, int(s.Size)); !ok {
					for _, t := range e.Spans[:j] {
						k.Free(t.Buf)
					}
					break
				}
			}
		}
		if !ok {
			e = fsclient.Entry{Index: i, Ino: e.Ino}
		}
		es = append(es, e)
	}
	slices.Reverse(es)
	return es, unread
}

// Generation is the one the next state is to name.
func (k *Kept) Generation() uint64 { return k.generation }

// put writes e over the older copy of the entry at place i, the copy's number last: a crash before it
// leaves a copy whose checksum fails, and the other as it was.
func (k *Kept) put(i uint32, e *fsclient.Entry) {
	n := &k.numbers[i-1]
	*n++
	encodeCopy(&k.scratch, e, k.generation, *n)
	at := (int(i-1)*2 + int(*n%2)) * keptCopy
	for _, w := range copyWrites {
		if w.from == copyNumber {
			atomic.StoreUint64((*uint64)(unsafe.Pointer(&k.index[at+w.from])), binary.NativeEndian.Uint64(k.scratch[w.from:]))
		} else {
			copy(k.index[at+w.from:], k.scratch[w.from:w.to])
		}
	}
}

// copyWrites are the parts of an entry's copy in the order put stores them.
var copyWrites = [...]span{{copyGen, copyLen}, {copyNumber, copyGen}}

func encodeCopy(c *[copyLen]byte, e *fsclient.Entry, generation, number uint64) {
	le := binary.LittleEndian
	le.PutUint64(c[copyNumber:], number)
	le.PutUint64(c[copyGen:], generation)
	le.PutUint64(c[copyIno:], e.Ino)
	le.PutUint64(c[copyEnd:], e.End)
	le.PutUint64(c[copyCtime:], uint64(e.Ctime))
	le.PutUint64(c[copyShift:], e.Shift)
	for i, s := range &e.Spans {
		b := c[copySpans+i*spanLen:][:spanLen]
		start := s.Base / core.ChunkSize * core.ChunkSize
		le.PutUint32(b, uint32(s.Base/core.ChunkSize))
		le.PutUint32(b[4:], uint32(s.Base-start))
		le.PutUint32(b[8:], uint32(s.Hi-start))
		le.PutUint32(b[12:], s.Buf.Slot)
		le.PutUint16(b[16:], uint16((s.At-start)/core.BlockSize))
		le.PutUint16(b[18:], uint16(s.Size/core.BlockSize))
	}
	le.PutUint32(c[copySum:], core.CRC32C(c[:copySum]))
}

// decodeEntry is the entry b, two copies, holds, its generation and number, as the newer whole copy says: one
// of Ino 0 where it was cleared, and none where no copy is whole, as in an entry never set, or where the newer names
// bytes outside its buffer, one chunk or the area's blocks. The copy before that one is no answer: its buffer
// may be another file's. The Buf's Gen is 0: the reader's pool hands the place out anew.
func decodeEntry(b []byte, blocks uint32) (e fsclient.Entry, generation, number uint64, ok bool) {
	for i := range uint64(2) {
		c := b[i*keptCopy:][:copyLen]
		if n := binary.LittleEndian.Uint64(c); n > number && n%2 == i && core.CRC32C(c[:copySum]) == binary.LittleEndian.Uint32(c[copySum:]) {
			e, generation, ok = decodeCopy(c, blocks)
			number = n
		}
	}
	return e, generation, number, ok
}

func decodeCopy(c []byte, blocks uint32) (e fsclient.Entry, generation uint64, ok bool) {
	le := binary.LittleEndian
	generation = le.Uint64(c[copyGen:])
	e = fsclient.Entry{Ino: le.Uint64(c[copyIno:]), End: le.Uint64(c[copyEnd:]), Ctime: int64(le.Uint64(c[copyCtime:])), Shift: le.Uint64(c[copyShift:])}
	if e.Ino == 0 {
		return fsclient.Entry{}, generation, true
	}
	ok = e.End <= maxFile
	for i := range e.Spans {
		s, held := decodeSpan(c[copySpans+i*spanLen:][:spanLen], blocks)
		after := i == 0 || e.Spans[i-1].Size != 0
		apart := !slices.ContainsFunc(e.Spans[:i], func(t fsclient.Span) bool { return t.Base/core.ChunkSize == s.Base/core.ChunkSize })
		ok = ok && held && (s.Size == 0 || after && apart)
		e.Spans[i] = s
	}
	return e, generation, ok
}

// decodeSpan is the span b holds, and whether its bytes fit its chunk, its buffer and the area's blocks: none, all zero, where
// it has no block.
func decodeSpan(b []byte, blocks uint32) (fsclient.Span, bool) {
	le := binary.LittleEndian
	start := uint64(le.Uint32(b)) * core.ChunkSize
	base, hi, slot, at, run := le.Uint32(b[4:]), le.Uint32(b[8:]), le.Uint32(b[12:]), uint32(le.Uint16(b[16:]))*core.BlockSize, uint32(le.Uint16(b[18:]))
	s := fsclient.Span{Buf: core.IOBuf{Slot: slot}, Size: run * core.BlockSize, At: start + uint64(at), Base: start + uint64(base), Hi: start + uint64(hi)}
	if run == 0 {
		return s, s == fsclient.Span{}
	}
	return s, run <= core.ChunkSize/core.BlockSize && at <= base && base < hi && hi <= core.ChunkSize && hi-at <= s.Size && uint64(slot)+uint64(run) <= uint64(blocks)
}

// maxFile is the largest file.
const maxFile = core.ChunkSize << 32
