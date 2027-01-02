package fsclient

import (
	"bytes"
	"math"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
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

// look is an op's look at the bytes between the end of its node's writes and end, its own start or
// the size it sets. seen is what of the file's allocation it has looked at and over what it looks at
// now, both from the byte they name to end; at is where the next window starts, and stale one past
// the last byte found that is not zero. busy is set while its reads are out, dirty once one found a
// byte no write of the node's explains, and settling while its Txn is. fetching is set while the
// file's attributes are read beside it, and fresh once o need not read them.
type look struct {
	end, at, stale  uint64
	seen, over      meta.Purge
	busy, dirty     bool
	settling        bool
	fetching, fresh bool
	askedChunks
}

// askedChunks is the chunks a call of the window of a look or a clear is out for: the first outs of out.
type askedChunks struct {
	out  [lookChunks]uint32
	outs int
}

func (a *askedChunks) ask(c uint32) { a.out[a.outs], a.outs = c, a.outs+1 }

func (a *askedChunks) answered(c uint32) {
	a.outs--
	a.out[slices.Index(a.out[:], c)] = a.out[a.outs]
}

// unseen is the first byte from at on of a chunk p covers and l has not looked at, l.end if there is
// none before it.
func (l *look) unseen(p *meta.Purge, at uint64) uint64 {
	s := &l.seen
	for at < l.end {
		switch c := at / core.ChunkSize; {
		case c >= p.End:
			return l.end
		case p.HoleLo <= c && c < p.HoleHi:
			at = p.HoleHi * core.ChunkSize
		case at < s.Start || c >= s.End || s.HoleLo <= c && c < s.HoleHi:
			return at
		case c < s.HoleLo:
			at = s.HoleLo * core.ChunkSize
		default:
			at = s.End * core.ChunkSize
		}
	}
	return l.end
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

// unread reports that o, a write that starts past the node's reach, must read the file's attributes
// before it may trust the ones the node holds: another node may have raised the allocation, or
// filled its hole, wherever o has a gap. A write that raises the allocation need not, nor a call
// that sets the size, as its Txn checks them.
func (m *Machine) unread(o *op, n *node) bool {
	return o.req.Opcode == fuseproto.OpWrite && !o.look.fresh && !past(o, n) && !m.plant.lookOnce && !m.plant.lookUnread
}

// gap reports that o, which writes from byte end on or sets the size to it, has bytes to look at
// first: the allocation holds chunks between the node's reach and end that o has not looked at,
// which may hold what a client wrote there and never committed, or the node's attributes may be too
// old to tell.
func (m *Machine) gap(o *op, n *node, ino, end uint64) bool {
	if end <= max(n.attr.Size, n.written) {
		return false
	}
	lo := m.reach(n, ino)
	if lo >= end {
		return false
	}
	if o.look.end != end {
		o.look = look{end: end}
	}
	p := n.attr.Allocated(lo)
	return m.unread(o, n) || o.look.unseen(&p, lo) < end
}

// looks has o, which holds n, read its gap up to end, and the file's attributes beside it, and
// settle the file if the gap holds bytes, and reports whether o waits for that.
func (m *Machine) looks(o *op, n *node, ino, end uint64, out *Output) bool {
	if !m.gap(o, n, ino, end) {
		return false
	}
	l := &o.look
	l.at, l.stale, l.busy, l.dirty = m.reach(n, ino), 0, true, false
	l.over = n.attr.Allocated(l.at)
	if l.fetching = m.unread(o, n); l.fetching {
		m.fetch(o, ino, false, out)
	}
	m.lookOn(o, ino, out)
	return true
}

// lookOn reads the first piece of each chunk in the next window of o's gap, and reports whether
// any was left.
func (m *Machine) lookOn(o *op, ino uint64, out *Output) bool {
	l, sent := &o.look, false
	for range lookChunks {
		at := l.unseen(&l.over, l.at)
		if at >= l.end {
			break
		}
		l.at = (at/core.ChunkSize + 1) * core.ChunkSize
		m.peek(o, ino, at, lookFirst, out)
		sent = true
	}
	return sent
}

// peek reads up to n bytes of o's gap from at, within its chunk.
func (m *Machine) peek(o *op, ino, at, n uint64, out *Output) {
	l, c := &o.look, at/core.ChunkSize
	l.ask(uint32(c))
	end := min((c+1)*core.ChunkSize, l.end)
	out.Chunks = append(out.Chunks, ChunkCall{Token: m.token(o, 0, waitChunk), Read: true, File: m.file(ino), Off: at, N: uint32(min(n, end-at))})
}

// peeked takes a completed read of o's gap: the next piece of a chunk that exists follows, unless a
// byte past the node's reach is not zero. The reach is read again, as a write of the node's own may
// have landed meanwhile.
func (m *Machine) peeked(o *op, c *chunkstore.Completion, out *Output) {
	ino := o.req.NodeID
	l := &o.look
	l.answered(uint32(c.Off / core.ChunkSize))
	if c.Status != chunkstore.StatusOK {
		o.errno, o.cause = errnoOf(c.Status), causeOf(c.Status)
	} else if c.Buf != core.NoBuf {
		b := m.pool.Bytes(c.Buf)[c.Off%core.BlockSize:]
		if k := lastSet(b[:min(len(b), int(c.Len))]); k > 0 {
			l.stale = max(l.stale, c.Off+uint64(k))
		}
	}
	if m.plant.settlesOn {
		l.stale = math.MaxUint64
	}
	l.dirty = l.dirty || l.stale > m.reach(m.node(ino), ino) && !m.plant.unsettled
	if next := c.Off + uint64(c.Len); o.errno == 0 && !l.dirty && c.Version != 0 && next%core.ChunkSize != 0 && next < l.end {
		m.peek(o, ino, next, lookPiece, out)
	}
	m.lookDone(o, out)
}

// lookDone goes on with o's look once every read of it out is answered: with the next window, and once
// none is left with o, or, if a byte past the node's reach is not zero, a settle of the file. The
// attributes read beside the look are taken first. What they add to the allocation o looks at in
// turn, and it looks again from the node's new reach when that explains the bytes found, as the
// look stopped there.
func (m *Machine) lookDone(o *op, out *Output) {
	ino, l := o.req.NodeID, &o.look
	if o.pending > 0 {
		return
	}
	if o.errno == 0 && m.fenced(&o.req) {
		o.errno = EIO
	}
	if o.errno == 0 && !l.dirty && m.lookOn(o, ino, out) {
		return
	}
	l.busy = false
	if o.errno == 0 && l.fetching && !m.older(o, ino) {
		if _, ok := m.took(o, ino); !ok {
			o.errno = ENOENT
		}
		l.fresh = true
	}
	n := m.node(ino)
	if o.errno == 0 && l.dirty && l.stale > m.reach(n, ino) {
		m.settle(o, n, ino, out)
		return
	}
	if !l.dirty {
		l.seen = l.over
	}
	if m.plant.lookOnce {
		l.seen = meta.Purge{End: math.MaxUint64}
	}
	m.run(o, out)
}

// settle puts a purge entry that has the owner ask each mount for the end of its writes and the
// purger zero what lies past the highest. Its Txn has no replay ID, as the request's own names the
// Txn that answers it. If the node's attributes hold no chunk past the size any more, as another
// node cut the file under the look, o starts again from fresh ones.
func (m *Machine) settle(o *op, n *node, ino uint64, out *Output) {
	o.look.settling = true
	o.attr = n.attr
	o.attr.Ctime = meta.Ctime(&n.attr, o.now)
	req := o.fs.Req
	o.fs.Req = nil
	err := o.fs.Settle(ino, &n.attr, o.now)
	o.fs.Req = req
	if err == meta.ErrSettled {
		o.look = look{}
		o.step, o.again = 0, true
		m.run(o, out)
		return
	}
	m.settles(o, ino)
	m.build(o, err, out)
}

// settleDone takes the answer to o's settle: committed, o waits for the entry to go as an extension
// does, and need look again only at what the allocation gains after it; one whose check failed
// starts o again from fresh reads.
func (m *Machine) settleDone(o *op, r *meta.Result, err error, out *Output) {
	o.look.settling = false
	if err != nil {
		m.failFor(o, causeOfMeta(err), EIO, out)
		return
	}
	if r.FailedCheck >= 0 {
		m.refused(o)
		o.step, o.again = 0, true
		m.run(o, out)
		return
	}
	ino := o.req.NodeID
	n := m.node(ino)
	// As a raise's, its Txn compares no mtime.
	o.attr.Mtime = max(o.attr.Mtime, n.attr.Mtime)
	if !m.passed(n, &o.attr) {
		m.bring(n, &n.attr, &o.attr)
	}
	o.look.fresh = true
	if !m.plant.settlesOn {
		o.look.seen = o.attr.Allocated(o.attr.Size)
	}
	n.lowered = m.seq
	m.answered(o, trace.FileGapSettled, settlesTo(o))
	m.unlock(o, out)
	o.step = writePurge
	m.purge(o, ino, false, out)
}
