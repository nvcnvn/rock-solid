package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// fallocPunched is the step of a punch whose chunk punches completed.
const fallocPunched = 1

// fallocate answers FALLOCATE. An allocation reserves nothing, as the store is thin: one raising
// the size runs as a SETATTR of the size, never lowering it, and one under KEEP_SIZE only checks
// that the volume's size has room for it. A punch flushes the file's buffered writes, zeroes the
// range through the chunks' punches, then sets the mtime as a SETATTR does, so another node's
// next open drops its cache of the file.
func (m *Machine) fallocate(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	off, end := o.req.Offset, o.req.Offset+o.req.Length
	switch {
	case o.req.Setattr.Valid != 0:
		m.setattr(o, out)
	case end < off || end > core.ChunkSize<<32:
		m.fail(o, EFBIG, out)
	case o.req.OpFlags == 0 && end > shown(n).Size:
		o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: end}
		m.setattr(o, out)
	case o.req.OpFlags == 0:
		m.empty(o, out)
	case o.req.OpFlags == fuseproto.FallocKeepSize:
		grow := end - min(end, shown(n).Size)
		if m.fits(o, n, end, nil, out) {
			if o.sized {
				m.use.grown -= grow
			}
			m.empty(o, out)
		}
	case o.req.OpFlags != fuseproto.FallocPunchHole|fuseproto.FallocKeepSize:
		m.fail(o, EOPNOTSUPP, out)
	case o.step == fallocPunched:
		o.step = 0
		o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrMtimeNow}
		m.setattr(o, out)
	case !m.lock(o, n) || !m.flush(o, n, out):
	case off >= min(end, shown(n).Size):
		m.empty(o, out)
	default:
		o.step = fallocPunched
		m.chunks(o, ChunkCall{Off: off, Punch: min(end, shown(n).Size) - off}, out)
	}
}

// lseek answers SEEK_DATA and SEEK_HOLE from the file's attributes, read first: past alloc_end
// no chunk holds data, so the bytes from there to the size are a hole, and the bytes below it
// count as data, as the machine knows no more of which chunks exist.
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
	data := min(a.Size, a.AllocEnd*core.ChunkSize)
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
