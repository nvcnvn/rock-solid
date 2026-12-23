package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// undo is what a failed O_DIRECT WRITE leaves its handle until the next SETATTR of a size through it.
// The kernel sends one, of the size it holds, when a direct call past that size fails
// (fuse_direct_IO, fuse_do_truncate), and holds the inode lock from the call to its answer. That size
// may be from before another node's commit, whose bytes the cut must leave.
type undo struct {
	// owed is set by the failure of a WRITE, an append's sent at off if appended, whose call the mount
	// placed shift past that if moved.
	owed, appended, moved bool
	off, shift            uint64
}

// failedDirect notes the failure of o if the kernel may then undo its call.
func (m *Machine) failedDirect(o *op) {
	h := m.handles[o.req.Fh]
	if o.req.Opcode != fuseproto.OpWrite && !o.write || o.copy || o.req.Flags&openDirect == 0 || h == nil || m.plant.undoCuts {
		return
	}
	// The kernel sends an append at the size it holds, so it undoes each, but through a direct handle
	// only an io_uring's or libaio's.
	u := undo{owed: true, appended: o.req.Flags&openAppend != 0 && !h.direct, moved: o.placed, off: o.from, shift: o.req.Offset - o.from}
	if o.req.Flags&openAppend == 0 {
		u.off = o.req.Offset
	}
	if !u.moved && h.undo.moved {
		return
	}
	m.changed = m.changed || !h.undo.owed
	h.undo = u
}

// settled drops what a failed direct WRITE left handle r.Fh, before the kernel's truncate or without
// one, once r shows that call over: an fsync takes the inode lock, and so does the next write call,
// told by a WRITE without O_DIRECT, or one that starts no later than the one that failed, as a call's
// parts are sent in order. A WRITE resent, or from the page cache, shows nothing.
func (m *Machine) settled(r *fuseproto.Request) {
	h := m.handles[r.Fh]
	if h == nil || !h.undo.owed {
		return
	}
	if r.Opcode == fuseproto.OpFsync || r.Opcode == fuseproto.OpWrite && (r.Offset <= h.undo.off || r.Flags&openDirect == 0) && r.Unique&fuseproto.UniqueResend == 0 && r.OpFlags&fuseproto.WriteCache == 0 {
		h.undo, m.changed = undo{}, true
	}
}

// undoes takes o, a SETATTR of a size through a handle a direct WRITE failed on, for the kernel's
// undoing of the call if that was an append: it then cuts at most what the node wrote since the size
// was last committed. For any other WRITE it may be a program's own ftruncate, as the kernel sends none
// for a call inside the size it holds: it fails if it would cut what is committed (unsure), since the
// kernel drops the answer of its own, and a program asks again.
func (m *Machine) undoes(o *op, n *node) {
	s := &o.req.Setattr
	h := m.handles[s.Fh]
	if o.step != 0 || o.req.Opcode != fuseproto.OpSetattr || s.Valid&(fuseproto.AttrSize|fuseproto.AttrFh) != fuseproto.AttrSize|fuseproto.AttrFh || h == nil || !h.undo.owed {
		return
	}
	u := h.undo
	h.undo = undo{}
	if !u.appended || s.Size > u.off {
		o.unsure = true
		return
	}
	size := shown(n).Size
	if u.moved {
		size = min(s.Size+u.shift, size)
	}
	o.undoes, s.Size = true, size
}

// undoing reports a SETATTR in hand that may undo a failed direct WRITE of handle fh.
func (m *Machine) undoing(fh uint64) bool {
	return slices.ContainsFunc(m.ops, func(o *op) bool { return (o.undoes || o.unsure) && o.req.Setattr.Fh == fh })
}
