package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Handle is a file handle the kernel holds, which a successor adopting the mount takes: its number,
// its file, and Lost, set while the file has writes no commit carried, which a crash loses.
type Handle struct {
	Fh, Ino uint64
	Lost    bool
}

// Handles appends to dst each file handle the mount gave the kernel under its session, one whose
// RELEASE is in hand included until its reply: a successor that missed it would get the resent
// RELEASE of a handle it does not know and leave the file registered. A handle that still owes
// the kernel an EIO stays Lost.
func (m *Machine) Handles(dst []Handle) []Handle {
	for _, fh := range m.files {
		if h := m.handles[fh]; h.session == m.cfg.Session {
			n := m.nodes[h.ino]
			dst = append(dst, Handle{Fh: fh, Ino: h.ino, Lost: h.lost || n != nil && n.wrote})
		}
	}
	for _, o := range m.ops {
		if o.req.Opcode == fuseproto.OpRelease && o.step == 1 {
			dst = append(dst, Handle{Fh: o.req.Fh, Ino: o.req.NodeID})
		}
	}
	return dst
}

// adopt takes the handles a predecessor gave the kernel under the machine's session: each counts
// as an open of its file, which a new owner's re-registration names and the last RELEASE ends.
func (m *Machine) adopt(handles []Handle) {
	for _, a := range handles {
		n := m.node(a.Ino)
		n.sess = m.cfg.Session
		if n.opens++; n.opens == 1 {
			m.held = append(m.held, a.Ino)
		}
		m.handles[a.Fh] = &handle{ino: a.Ino, session: m.cfg.Session, file: true, lost: a.Lost}
		m.files = append(m.files, a.Fh)
	}
	m.changed = true
}

// lost reports a WRITE, FLUSH or FSYNC on a handle whose writes the predecessor lost, which fails
// with EIO once, as a kernel reports a lost writeback once to each open file.
func (m *Machine) lost(r *fuseproto.Request) bool {
	switch r.Opcode {
	case fuseproto.OpWrite, fuseproto.OpFlush, fuseproto.OpFsync:
	default:
		return false
	}
	h := m.handles[r.Fh]
	if h == nil || !h.lost {
		return false
	}
	h.lost, m.changed = false, true
	return true
}

// unfile drops released handle fh from files.
func (m *Machine) unfile(fh uint64) {
	i := slices.Index(m.files, fh)
	m.files[i] = m.files[len(m.files)-1]
	m.files = m.files[:len(m.files)-1]
	m.changed = true
}
