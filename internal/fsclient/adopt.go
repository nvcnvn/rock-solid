package fsclient

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Handle is a file handle the kernel holds, which a successor adopting the mount takes: its number,
// its file, the unique of the OPEN or CREATE that handed it out, without UniqueResend, Lost, set
// while the file has acknowledged writes past its committed size, which a crash loses, Wrote, set
// while it has only writes inside it, whose attributes no commit carried, and Fenced, set when it
// was opened under a session the mount has left. Failed is the unique of the FLUSH or FSYNC that
// took a Lost handle's EIO, without UniqueResend, which fails again if resent. AttrLost is the
// unique, without UniqueResend, of the last revalidation of its file that a resume dropped while
// resent: the kernel discards the answer of each sent no later, which fails EIO. Unheld is set on
// one whose release the mount began, the kernel's RELEASE or its own of one the kernel never
// took, which a successor ends. Direct is set on one its open answered with direct I/O, which
// the kernel reads around its page cache.
type Handle struct {
	Fh, Ino, Open, Failed, AttrLost     uint64
	Lost, Wrote, Fenced, Unheld, Direct bool
}

// Handles appends to dst each file handle the mount gave the kernel. A handle that still owes the
// kernel an EIO stays Lost, and one of a session the mount left stays Fenced, failing every
// request as here, its RELEASE in hand too: a successor would count an open the owner no longer
// does. One whose release is in hand, the kernel's or the machine's own (unheld), is Unheld until
// its deregistration is answered, unless its session was left: the successor deregisters it again
// and answers its resent RELEASE.
func (m *Machine) Handles(dst []Handle) []Handle {
	for _, fh := range m.files {
		h := m.handles[fh]
		n := m.nodes[h.ino]
		fenced := h.session != m.cfg.Session
		if h.unheld {
			if !fenced {
				dst = append(dst, Handle{Fh: fh, Ino: h.ino, Unheld: true})
			}
			continue
		}
		lost := !fenced && (h.lost != 0 || n != nil && (uncommitted(n) || n.wb.buf != core.NoBuf))
		a := Handle{Fh: fh, Ino: h.ino, Open: h.open, Failed: h.failed, Fenced: fenced, Lost: lost, Wrote: !fenced && !lost && n != nil && n.wrote, Direct: h.direct}
		if n != nil && !fenced {
			a.AttrLost = n.attrLost
		}
		dst = append(dst, a)
	}
	for _, o := range m.ops {
		if o.req.Opcode != fuseproto.OpRelease || o.step != 1 {
			continue
		}
		fenced := o.mreq.Session != m.cfg.Session
		switch {
		case !fenced:
			dst = append(dst, Handle{Fh: o.req.Fh, Ino: o.req.NodeID, Unheld: true})
		case o.req.Unique != 0:
			dst = append(dst, Handle{Fh: o.req.Fh, Ino: o.req.NodeID, Fenced: true})
		}
	}
	return dst
}

// uncommitted reports acknowledged writes to n past its committed size, which a crash loses: one
// inside the size has its data on the chunks already.
func uncommitted(n *node) bool { return n.wrote && n.written > n.attr.Size }

// adopt takes the handles a predecessor gave the kernel: each under the machine's session counts
// as an open of its file, which a new owner's re-registration names and the last RELEASE ends, or
// a resent OPEN or CREATE of its Open hands out again (handOut): the predecessor listed it before
// that reply, which the kernel may never have taken. A Fenced one takes session 0, which no mount
// serves under, so it fails as it did at the predecessor. A Lost or Wrote one's file commits its
// attributes, read first, at its next FLUSH or FSYNC with that request's time as its mtime: the
// predecessor's writes inside the size are on the chunks, but another node's kernel keeps its
// pages of the file across an open until its mtime changes. An Unheld one it releases at once, a
// Fenced Unheld one it drops.
func (m *Machine) adopt(handles []Handle, out *Output) {
	for _, a := range handles {
		if a.Fenced && a.Unheld {
			continue
		}
		if a.Fenced {
			m.handles[a.Fh] = &handle{ino: a.Ino, file: true, open: a.Open, adopted: true, direct: a.Direct}
			m.files = append(m.files, a.Fh)
			continue
		}
		n := m.node(a.Ino)
		n.sess, n.wrote, n.attrLost = m.cfg.Session, n.wrote || a.Lost || a.Wrote, max(n.attrLost, a.AttrLost)
		n.dropped, n.lossy = true, n.lossy || a.Lost
		n.reads.add(0, 1<<64-1, 0)
		if n.opens++; n.opens == 1 {
			m.held = append(m.held, a.Ino)
		}
		m.handles[a.Fh] = &handle{ino: a.Ino, session: m.cfg.Session, file: true, lost: lostErr(a.Lost), open: a.Open, failed: a.Failed, adopted: true, direct: a.Direct}
		m.files = append(m.files, a.Fh)
	}
	m.changed = true
	for _, a := range handles {
		if a.Unheld && !a.Fenced {
			m.unheld(a.Fh, out)
		}
	}
}

// lost is the errno of a FLUSH or FSYNC on a handle whose acknowledged writes were lost, 0 if
// none: a failed flush's, or EIO for writes the predecessor lost. It fails the request once, as a
// kernel reports a lost writeback once to each open file, at its next fsync or close, and again,
// EIO, when resent: a crash may have cut that reply after the state that cleared Lost.
// The resent one reports writes lost at that crash too, as a kernel folds every writeback error
// before an fsync returns into its EIO, so the handle is Lost no more. A WRITE does not fail: the
// kernel drops its error when an earlier part of the same call was written, as one the
// predecessor answered before its crash is.
func (m *Machine) lost(r *fuseproto.Request) fuseproto.Errno {
	switch r.Opcode {
	case fuseproto.OpFlush, fuseproto.OpFsync:
	default:
		return 0
	}
	h := m.handles[r.Fh]
	u := r.Unique &^ fuseproto.UniqueResend
	switch {
	case h == nil:
		return 0
	case h.failed != u && h.lost == 0:
		return 0
	}
	e := cmp.Or(h.lost, EIO)
	h.lost, h.failed, m.changed = 0, u, true
	if m.plant.lossKept {
		h.lost = e
	}
	return e
}

func lostErr(lost bool) fuseproto.Errno {
	if lost {
		return EIO
	}
	return 0
}

// unfile drops released handle fh from files.
func (m *Machine) unfile(fh uint64) {
	i := slices.Index(m.files, fh)
	m.files[i] = m.files[len(m.files)-1]
	m.files = m.files[:len(m.files)-1]
	m.changed = true
}

// unheld releases fh, which a resent OPEN or CREATE that failed handed out at its first send, as
// a RELEASE of it would, under unique 0, which takes no reply. Its handle is listed Unheld, so a
// successor releases it too: no RELEASE of it would reach one.
func (m *Machine) unheld(fh uint64, out *Output) {
	h := m.handles[fh]
	h.unheld, m.changed = true, true
	o := m.newOp()
	o.req.Opcode, o.req.NodeID, o.req.Fh = fuseproto.OpRelease, h.ino, fh
	m.mutating(o)
	m.run(o, out)
}

// resent is the file handle of the machine's session that the first send of resent OPEN or CREATE
// r handed out, 0 if none. One of a session the mount left is dropped, also when r fails: the
// kernel never took it.
func (m *Machine) resent(r *fuseproto.Request) uint64 {
	if r.Unique&fuseproto.UniqueResend == 0 {
		return 0
	}
	for _, fh := range m.files {
		h := m.handles[fh]
		if h.open != r.Unique&^fuseproto.UniqueResend {
			continue
		}
		if h.session == m.cfg.Session {
			return fh
		}
		delete(m.handles, fh)
		m.freeFh = append(m.freeFh, h)
		m.unfile(fh)
		return 0
	}
	return 0
}
