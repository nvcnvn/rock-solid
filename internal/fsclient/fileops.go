package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// The steps of a FALLOCATE that allocates raising the size, or punches.
const (
	fallocFetched = iota + 1
	fallocPunched
)

// fallocate answers FALLOCATE. An allocation reserves nothing, as the store is thin: one raising
// the size runs as a SETATTR of the size, never lowering it, and one under KEEP_SIZE only checks
// that the volume's size has room for it. A punch flushes the node's buffered writes to the file,
// zeroes the range below the size and alloc_end, its ends outside the hole, as fresh attributes
// give them, through the chunks' punches, then sets the mtime as a SETATTR does, so another node's next open drops its
// cache of the file. Its range may pass the largest file. A zero range is a punch, as neither
// reserves space. Without KEEP_SIZE it first checks that the volume's size has room, zeroes past
// the size too, where a write no commit counted may have left bytes, then raises the size to its end.
func (m *Machine) fallocate(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	off, end := o.req.Offset, o.req.Offset+o.req.Length
	grows := o.req.OpFlags&fuseproto.FallocKeepSize == 0
	zero := o.req.OpFlags&^fuseproto.FallocKeepSize == fuseproto.FallocZeroRange
	punch := zero || o.req.OpFlags == fuseproto.FallocPunchHole|fuseproto.FallocKeepSize
	switch {
	case o.req.Setattr.Valid != 0:
		m.setattr(o, out)
	case end < off || end > core.ChunkSize<<32 && (grows || !punch):
		m.fail(o, EFBIG, out)
	case o.req.OpFlags == fuseproto.FallocKeepSize:
		grow := end - min(end, shown(n).Size)
		if m.fits(o, n, end, nil, out) {
			if o.sized {
				m.use.grown -= grow
			}
			m.empty(o, out)
		}
	case o.req.OpFlags != 0 && !punch:
		m.fail(o, EOPNOTSUPP, out)
	case o.step == fallocPunched:
		// The bytes are zeroed, so a file truncated meanwhile is not refused for space.
		o.step, o.sized = 0, true
		o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrMtimeNow}
		if grows && end > m.sure(n) {
			o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrMtimeNow, Size: end}
		}
		m.setattr(o, out)
	case o.step == 0 || o.step == writeQuota:
		if (o.step == 0 || m.fits(o, n, end, nil, out)) && m.lock(o, n) && m.flush(o, n, out) {
			m.fetch(o, ino, false, out)
			o.step = fallocFetched
		}
	case m.older(o, ino):
		m.fetch(o, ino, false, out)
	default:
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
		if m.fenced(&o.req) {
			m.fail(o, EIO, out)
			return
		}
		if zero && grows && !m.fits(o, n, end, nil, out) {
			return
		}
		a := shown(n)
		stop := min(end, a.AllocEnd*core.ChunkSize)
		if !zero || !grows {
			stop = min(stop, a.Size)
		}
		if lo, hi := a.HoleLo*core.ChunkSize, a.HoleHi*core.ChunkSize; lo < hi {
			// A partial punch of a chunk in the hole writes a zero block there, which no purge,
			// skipping the hole, frees.
			if off >= lo && off < hi {
				off = hi
			}
			if stop > lo && stop <= hi {
				stop = lo
			}
		}
		switch {
		case grows && end > m.sure(n) && (!punch || off >= stop):
			o.step = 0
			o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: end}
			m.setattr(o, out)
		case !punch || off >= stop:
			m.empty(o, out)
		default:
			o.step = fallocPunched
			m.chunks(o, ChunkCall{Off: off, Punch: stop - off}, out)
		}
	}
}

// sure is the size n shows, but for its own writes past the stored one when a purge that may be pending can be
// that of a truncate which cut them: a call that finds the file long enough by those alone would leave it short.
func (m *Machine) sure(n *node) uint64 {
	if m.unpurged(n) {
		return n.attr.Size
	}
	return shown(n).Size
}

// lseek answers SEEK_DATA and SEEK_HOLE from the file's attributes, fetched first: past alloc_end,
// or the hole that ends it, no chunk holds data, so the bytes from there to the size are a hole,
// and the bytes below count as data, as the machine knows no more of which chunks exist. A hole
// below that counts as data too: its first chunk's start is a hole but rarely where the data before it ends, and
// xfstests' seek_sanity_test (generic/285, 490) takes only that end, or the "no holes" answers
// (SEEK_HOLE at the size, SEEK_DATA where asked), from a file system whose first hole it finds at
// the size.
func (m *Machine) lseek(o *op, out *Output) {
	ino := o.req.NodeID
	if o.step == 0 || m.older(o, ino) {
		m.fetch(o, ino, false, out)
		o.step = 1
		return
	}
	n, ok := m.took(o, ino)
	if !ok {
		m.fail(o, ENOENT, out)
		return
	}
	a := shown(n)
	data := min(a.Size, a.End()*core.ChunkSize)
	off := o.req.Offset
	switch {
	case off >= a.Size || o.req.OpFlags == fuseproto.SeekData && off >= data:
		m.fail(o, ENXIO, out)
		return
	case o.req.OpFlags == fuseproto.SeekHole:
		off = max(off, data)
	}
	out.Replies = fuseproto.AppendLseek(out.Replies, o.req.Unique, off)
	m.done(o)
}

// copyRange starts a COPY_FILE_RANGE as a READ of at most MaxWrite bytes of the source; copied
// then writes what it read to the destination as a WRITE, whose answer is the copy's.
func (m *Machine) copyRange(o *op, out *Output) {
	if m.fenced(&fuseproto.Request{Opcode: fuseproto.OpWrite, Fh: o.req.OutFh}) {
		m.fail(o, EIO, out)
		return
	}
	m.node(o.req.OutNodeID).last = m.seq
	o.req.Opcode, o.req.Size, o.copy = fuseproto.OpRead, uint32(min(o.req.Length, MaxWrite)), true
	m.read(o, out)
}

// copied writes what a copy read, the READ's reply buffer kept until the copy ends.
func (m *Machine) copied(o *op, out *Output) {
	data := m.pool.Bytes(o.buf)[fuseproto.OutHeaderSize : fuseproto.OutHeaderSize+int(o.req.Size)]
	o.src, o.buf = o.buf, core.NoBuf
	o.req.Opcode, o.req.NodeID, o.req.Fh, o.req.Offset, o.step = fuseproto.OpWrite, o.req.OutNodeID, o.req.OutFh, o.req.OutOffset, 0
	if m.fenced(&o.req) {
		m.fail(o, EIO, out)
		return
	}
	m.write(o, data, out)
}

// perCall answers the opcodes whose ENOSYS the kernel would remember for the mount's life.
func (m *Machine) perCall(o *op, out *Output) {
	switch o.req.Opcode {
	case fuseproto.OpAccess, fuseproto.OpFsyncdir:
		m.empty(o, out)
	case fuseproto.OpRename2:
		m.fail(o, EINVAL, out)
	case fuseproto.OpTmpfile:
		m.fail(o, EOPNOTSUPP, out)
	case fuseproto.OpFallocate:
		m.fallocate(o, out)
	case fuseproto.OpLseek:
		m.lseek(o, out)
	case fuseproto.OpCopyFileRange:
		m.copyRange(o, out)
	default:
		m.fail(o, fuseproto.ENOSYS, out)
	}
}
