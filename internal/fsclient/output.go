package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Read asks for the keys of [Start, End), at most Limit, from the shard leader's lease reads; Reg
// makes it an open or a release of the file by Session's Mount at the file's owner, or the answer
// to the drain of the file by the owner of Term.
type Read struct {
	Token      uint64
	Start, End []byte
	Limit      int
	Reg        byte
	Session    uint64
	Mount      uint32
	Term       uint64
	// Drain, Mark and Chunk are meta.Read's.
	Drain, Mark uint64
	Chunk       uint32
	// Poll holds the Read for After before it is sent, PurgePoll if After is 0.
	Poll  bool
	After core.Tick
}

// Drop asks that the kernel drop its attributes and pages of file Ino (AppendDrop) and then ask for the attributes until it holds the
// size answered (fuseproto.SizeTaken), and DropDone for Token after that. One with a Size asks for no attributes: the kernel drops
// the pages, raises its size to Size by a store of the file's last byte, Last, and drops them again. The kernel waits there for each page a READ or WRITE in
// hand holds locked, and for the answer, so the loop that gives those never does it. Gen is the generation of the inode's handle.
type Drop struct {
	Token, Ino uint64
	Gen        uint32
	Size       uint64
	Last       byte
}

// AppendDrop appends the notification that drops the pages, one FUSE frame.
func (d Drop) AppendDrop(dst []byte) []byte { return fuseproto.AppendInvalInode(dst, d.Ino, 0, 0) }

// AppendRaise appends the notification that raises the kernel's size to d's, one FUSE frame.
func (d Drop) AppendRaise(dst []byte) []byte {
	return fuseproto.AppendStore(dst, d.Ino, d.Size-1, []byte{d.Last})
}

// DropEnd is how a Drop ended.
type DropEnd byte

const (
	// DropSized is a kernel that holds the stored size.
	DropSized DropEnd = iota
	// DropUnsized is one that could not be asked, or took no answer: the size is to be raised by a Drop with a Size.
	DropUnsized
	// DropOld is one that keeps its size, as the holder is of a release that can do neither.
	DropOld
)

// TxnSend is a Txn to send, which stays unchanged until TxnDone settles Token.
type TxnSend struct {
	Token uint64
	Txn   *meta.Txn
}

// Output is what one call into the machine emits; the driver makes its calls in order.
type Output struct {
	// Replies holds FUSE reply frames back to back, each starting with its length, and Data the
	// replies carrying a READ's data, each a frame at the start of a pool buffer the driver writes
	// and frees.
	Replies []byte
	Data    []core.IOBuf
	Reads   []Read
	Txns    []TxnSend
	Chunks  []ChunkCall
	Openers []Opener
	Drops   []Drop
}

// Reset empties the output for reuse.
func (o *Output) Reset() {
	o.Replies, o.Data, o.Reads, o.Txns, o.Chunks, o.Openers, o.Drops = o.Replies[:0], o.Data[:0], o.Reads[:0], o.Txns[:0], o.Chunks[:0], o.Openers[:0], o.Drops[:0]
}
