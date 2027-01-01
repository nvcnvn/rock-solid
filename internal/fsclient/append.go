package fsclient

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Append is an O_APPEND WRITE in hand and where the mount placed it: its unique, without
// UniqueResend, and offset. A successor places it there again, over the bytes its first send may have
// stored, rather than at an end that send, or another WRITE of its call, moved.
type Append struct{ Unique, Offset uint64 }

// placed is an Append; saved is set once a state written lists it.
type placed struct {
	Append
	saved bool
}

// appending places an O_APPEND WRITE: one that the node sends under a lock of the file, or after taking
// one, at the end of the file as the daemon knows it, the stored size raised by the node's own
// writes, and reports whether it waits for the attributes first: when the node holds none, or took
// a lock key of the file since it last read them, which another node's appends under the lock may
// have moved. The kernel sends the size it holds, which it fetches for no write without
// writeback_cache (fuse_cache_write_iter, generic_write_checks), so two nodes' appends under the
// lock would land at one offset. An append under no lock keeps the kernel's offset.
func (m *Machine) appending(o *op, data []byte, out *Output) bool {
	if o.req.Flags&openAppend == 0 || o.copy || m.plant.appendAtKernel {
		return false
	}
	o.from = o.req.Offset
	if m.placedBefore(o) {
		if o.outOfTurn() {
			m.failFor(o, causeHandover, EIO, out)
			return true
		}
		return false
	}
	n := m.node(o.req.NodeID)
	if !n.appendFetch && !slices.ContainsFunc(m.locks, func(fl *fileLocks) bool {
		return fl.ino == o.req.NodeID && (fl.key != 0 || len(fl.owners) > 0)
	}) {
		m.placeAt(o, o.from, o.from)
		return false
	}
	if n.attr.Mode != 0 && !n.appendFetch {
		m.place(o, n)
		return false
	}
	if m.hold(o, len(data), out) {
		o.data = m.pool.Bytes(o.buf)[:len(data)]
		copy(o.data, data)
		o.req.Size, o.step = uint32(len(data)), writeAppend
		m.fetch(o, o.req.NodeID, false, out)
	}
	return true
}

// placedBefore places o, an O_APPEND WRITE, where its first send was, or beside the WRITEs in hand
// of its call, as far from them as the kernel sent it, and reports whether there were any. The
// kernel sends an append of more than MaxWrite with O_DIRECT as several WRITEs at once
// (fuse_direct_IO), and holds the inode lock until all are answered, so those in hand are of one call.
func (m *Machine) placedBefore(o *op) bool {
	if o.placed {
		return true
	}
	for _, a := range m.appends {
		if a.Unique == o.req.Unique&^fuseproto.UniqueResend {
			o.req.Offset, o.placed, o.low = a.Offset, true, o.from
			m.node(o.req.NodeID).moved(o)
			return true
		}
	}
	for _, p := range m.ops {
		if p.placed && p.req.NodeID == o.req.NodeID && !m.plant.piecesApart {
			m.placeAt(o, p.req.Offset+o.from-p.from, p.low)
			m.node(o.req.NodeID).moved(o)
			return true
		}
	}
	return false
}

// outOfTurn reports that o arrived after a later WRITE of its call that the mount moved to the end, so
// that o's place holds another append's bytes. The kernel queues them in order (flush_bg_queue).
func (o *op) outOfTurn() bool { return o.from < o.low && o.req.Offset != o.from }

// place places o and the WRITEs of its call that wait for the attributes as it did, at the end n
// shows and in the order of the kernel's offsets, whichever's attributes came first.
func (m *Machine) place(o *op, n *node) {
	low, end := o.from, shown(n).Size
	of := func(p *op) bool {
		return p == o || p.step == writeAppend && p.req.Opcode == fuseproto.OpWrite && p.req.NodeID == o.req.NodeID && !p.placed && !m.plant.piecesApart
	}
	for _, p := range m.ops {
		if of(p) {
			low = min(low, p.from)
		}
	}
	for _, p := range m.ops {
		if of(p) {
			m.placeAt(p, end+p.from-low, low)
			n.moved(p)
		}
	}
}

// moved notes how far past the kernel's offset o was placed. A WRITE that follows the last may be a
// later one of its call, placed nearer as the end is that of what landed of it. An end before the offset,
// as after another node's truncate, is no shift: the kernel holds the ends of the node's other writes. A successor's
// first may be of a call its predecessor had a part of, so it lowers no shift.
func (n *node) moved(o *op) {
	if n.next != 0 && o.from != n.next {
		n.shift = 0
	}
	n.shift, n.next = max(n.shift+o.from, o.req.Offset)-o.from, o.from+uint64(o.req.Size)
	n.strays(o)
}

func (m *Machine) placeAt(o *op, off, low uint64) {
	o.req.Offset, o.placed, o.low = off, true, low
	m.appends = append(m.appends, placed{Append: Append{Unique: o.req.Unique &^ fuseproto.UniqueResend, Offset: off}})
}

// Appends appends to dst the O_APPEND WRITEs a successor adopting the mount places as they were.
func (g *Mount) Appends(dst []Append) []Append {
	if g.m == nil {
		return append(dst, g.resumedAppends...)
	}
	return g.m.Appends(dst)
}

// Appends appends to dst the machine's (Mount.Appends).
func (m *Machine) Appends(dst []Append) []Append {
	for _, a := range m.appends {
		if m.plant.appendForgotten && a.saved && !m.inHand(&a) {
			continue
		}
		dst = append(dst, a.Append)
	}
	return dst
}

// ResumeAppends hands a mount that resumed a predecessor's session the Appends its predecessor's
// state carried, before the session's first SetSession.
func (g *Mount) ResumeAppends(as []Append) { g.resumedAppends = as }

// adoptAppends takes the predecessor's Appends.
func (m *Machine) adoptAppends(as []Append) {
	for _, a := range as {
		m.appends = append(m.appends, placed{Append: a, saved: true})
	}
}

func (m *Machine) inHand(a *placed) bool {
	return slices.ContainsFunc(m.ops, func(o *op) bool { return o.req.Unique&^fuseproto.UniqueResend == a.Unique })
}

// unsavedAppend reports that an Append still in hand is in no state written yet, and takes it for
// written: one answered in the pass that placed it needs none.
func (m *Machine) unsavedAppend() bool {
	unsaved := false
	for i := range m.appends {
		if a := &m.appends[i]; !a.saved && m.inHand(a) {
			a.saved, unsaved = true, true
		}
	}
	return unsaved
}

// forgetAppends drops the Appends no longer in hand, once the replies of a pass are written: a
// crash before them has the kernel resend their WRITEs.
func (g *Mount) forgetAppends() {
	if g.m == nil || len(g.m.appends) == 0 {
		return
	}
	g.m.appends = slices.DeleteFunc(g.m.appends, func(a placed) bool {
		if g.m.inHand(&a) || slices.ContainsFunc(g.waiting, func(w waitingFrame) bool {
			return binary.LittleEndian.Uint64(w.frame[8:])&^fuseproto.UniqueResend == a.Unique
		}) {
			return false
		}
		g.m.changed = g.m.changed || a.saved
		return true
	})
}
