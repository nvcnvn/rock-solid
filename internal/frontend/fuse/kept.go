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
	keptLayout = 1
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
	copyAt     = 24
	copyBase   = 32
	copyHi     = 40
	copyEnd    = 48
	copyCtime  = 56
	copyShift  = 64
	copySlot   = 72
	copyBlocks = 76
	copySum    = 80
	copyLen    = 84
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
		if e.Size == 0 {
			e.Buf = core.NoBuf
		} else if e.Buf, ok = k.AllocAt(e.Buf.Slot, int(e.Size)); !ok {
			e = fsclient.Entry{Index: i, Ino: e.Ino, Buf: core.NoBuf}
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
	le.PutUint64(c[copyAt:], e.At)
	le.PutUint64(c[copyBase:], e.Base)
	le.PutUint64(c[copyHi:], e.Hi)
	le.PutUint64(c[copyEnd:], e.End)
	le.PutUint64(c[copyCtime:], uint64(e.Ctime))
	le.PutUint64(c[copyShift:], e.Shift)
	le.PutUint32(c[copySlot:], e.Buf.Slot)
	le.PutUint32(c[copyBlocks:], e.Size/core.BlockSize)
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
	slot, run := le.Uint32(c[copySlot:]), le.Uint32(c[copyBlocks:])
	e = fsclient.Entry{Ino: le.Uint64(c[copyIno:]), At: le.Uint64(c[copyAt:]), Base: le.Uint64(c[copyBase:]), Hi: le.Uint64(c[copyHi:]),
		End: le.Uint64(c[copyEnd:]), Ctime: int64(le.Uint64(c[copyCtime:])), Shift: le.Uint64(c[copyShift:]), Buf: core.IOBuf{Slot: slot}}
	switch {
	case e.Ino == 0:
		return fsclient.Entry{}, le.Uint64(c[copyGen:]), true
	case run == 0:
		ok = e.At == 0 && e.Base == 0 && e.Hi == 0 && slot == 0
	default:
		ok = run <= core.ChunkSize/core.BlockSize && uint64(slot)+uint64(run) <= uint64(blocks) &&
			e.At%core.BlockSize == 0 && e.At <= e.Base && e.Base < e.Hi && e.Hi <= maxFile && e.Hi-e.At <= uint64(run)*core.BlockSize &&
			e.Base/core.ChunkSize == (e.Hi-1)/core.ChunkSize
		e.Size = run * core.BlockSize
	}
	return e, le.Uint64(c[copyGen:]), ok && e.End <= maxFile
}

// maxFile is the largest file.
const maxFile = core.ChunkSize << 32
