package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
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
}

// Reset empties the output for reuse.
func (o *Output) Reset() {
	o.Replies, o.Data, o.Reads, o.Txns, o.Chunks, o.Openers = o.Replies[:0], o.Data[:0], o.Reads[:0], o.Txns[:0], o.Chunks[:0], o.Openers[:0]
}
