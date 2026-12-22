package fsclient

import (
	"bytes"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const (
	// lookChunks is how many chunks of a gap a look reads at once, lookFirst what it reads of each
	// first, which tells one that does not exist, and lookPiece each piece after it.
	lookChunks = 16
	lookFirst  = 128 << 10
	lookPiece  = 1 << 20
)

var zeroBlock [core.BlockSize]byte

// lastSet is one past b's last byte that is not zero, 0 if none is.
func lastSet(b []byte) int {
	for len(b) >= core.BlockSize && bytes.Equal(b[len(b)-core.BlockSize:], zeroBlock[:]) {
		b = b[:len(b)-core.BlockSize]
	}
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return len(b)
}

// look is an op's look at the bytes between the end of its node's writes and its own start, or the
// size it sets: at is where the next window starts, end the gap's end and stale one past the last
// byte found that is not zero. busy is set while its reads are out, settling while its Txn is, and
// done once it need not look again.
type look struct {
	at, end, stale       uint64
	busy, settling, done bool
}

// reach is the end of the node's writes to n, of inode ino, acknowledged or sent: the bytes below
// it are the node's own or ones it looked over.
func (m *Machine) reach(n *node, ino uint64) uint64 {
	r := max(n.attr.Size, n.written)
	for _, p := range m.ops {
		if p.req.Opcode == fuseproto.OpWrite && p.req.NodeID == ino && p.step == writeChunk {
			r = max(r, p.req.Offset+uint64(p.req.Size))
		}
	}
	return r
}

// gap reports that o, which writes from byte end on or sets the size to it, has bytes to look at
// first: the allocation holds chunks between the node's reach and end, which may hold what a
// client wrote there and never committed.
func (m *Machine) gap(o *op, n *node, ino, end uint64) bool {
	if o.look.done || end <= max(n.attr.Size, n.written) {
		return false
	}
	lo := m.reach(n, ino)
	p := n.attr.Allocated(lo)
	return lo < end && p.Count() > 0 && p.Chunk(0)*core.ChunkSize < end
}

// looks has o, which holds n, read its gap up to end, and settle the file if it holds bytes, and
// reports whether o waits for that.
func (m *Machine) looks(o *op, n *node, ino, end uint64, out *Output) bool {
	if !m.gap(o, n, ino, end) {
		return false
	}
	o.look = look{at: m.reach(n, ino), end: end, busy: true}
	m.lookOn(o, n, ino, out)
	return true
}

// lookOn reads the first piece of each chunk in the next window of o's gap, and reports whether
// any was left.
func (m *Machine) lookOn(o *op, n *node, ino uint64, out *Output) bool {
	sent := false
	for range lookChunks {
		p := n.attr.Allocated(o.look.at)
		if p.Count() == 0 || p.Chunk(0)*core.ChunkSize >= o.look.end {
			break
		}
		at := max(o.look.at, p.Chunk(0)*core.ChunkSize)
		o.look.at = (at/core.ChunkSize + 1) * core.ChunkSize
		m.peek(o, ino, at, lookFirst, out)
		sent = true
	}
	return sent
}

// peek reads up to n bytes of o's gap from at, within its chunk.
func (m *Machine) peek(o *op, ino, at, n uint64, out *Output) {
	end := min((at/core.ChunkSize+1)*core.ChunkSize, o.look.end)
	out.Chunks = append(out.Chunks, ChunkCall{Token: m.token(o, 0, waitChunk), Read: true, File: m.file(ino), Off: at, N: uint32(min(n, end-at))})
}

// peeked takes a completed read of o's gap: the next piece of a chunk that exists follows, then the
// next window, and once all are in o goes on, or settles the file if a byte past the node's reach is
// not zero. The reach is read again, as a write of the node's own may have landed meanwhile.
func (m *Machine) peeked(o *op, c *chunkstore.Completion, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	if c.Status != chunkstore.StatusOK {
		o.errno = errnoOf(c.Status)
	} else if c.Buf != core.NoBuf {
		b := m.pool.Bytes(c.Buf)[c.Off%core.BlockSize:]
		if k := lastSet(b[:min(len(b), int(c.Len))]); k > 0 {
			o.look.stale = max(o.look.stale, c.Off+uint64(k))
		}
	}
	dirty := o.look.stale > m.reach(n, ino) && !m.plant.unsettled
	if next := c.Off + uint64(c.Len); o.errno == 0 && !dirty && c.Version != 0 && next%core.ChunkSize != 0 && next < o.look.end {
		m.peek(o, ino, next, lookPiece, out)
	}
	if o.pending > 0 || o.errno == 0 && !dirty && m.lookOn(o, n, ino, out) {
		return
	}
	o.look.busy = false
	if o.errno == 0 && dirty {
		m.settle(o, n, ino, out)
		return
	}
	o.look.done = true
	m.run(o, out)
}

// settle puts a purge entry that has the owner ask each mount for the end of its writes and the
// purger zero what lies past the highest. Its Txn has no replay ID, as the request's own names the
// Txn that answers it.
func (m *Machine) settle(o *op, n *node, ino uint64, out *Output) {
	o.look.settling = true
	o.attr = n.attr
	o.attr.Ctime = meta.Ctime(&n.attr, o.now)
	req := o.fs.Req
	o.fs.Req = nil
	err := o.fs.Settle(ino, &n.attr, o.now)
	o.fs.Req = req
	m.build(o, err, out)
}

// settleDone takes the answer to o's settle: committed, o waits for the entry to go as an extension
// does, and need not look again; one whose check failed starts o again from fresh reads.
func (m *Machine) settleDone(o *op, r *meta.Result, err error, out *Output) {
	o.look.settling = false
	if err != nil {
		m.fail(o, EIO, out)
		return
	}
	if r.FailedCheck >= 0 {
		o.step, o.again = 0, true
		m.run(o, out)
		return
	}
	ino := o.req.NodeID
	n := m.node(ino)
	n.attr, o.look.done = o.attr, true
	m.change(n)
	n.lowered = m.seq
	m.unlock(o, out)
	o.step = writePurge
	m.purge(o, ino, false, out)
}
