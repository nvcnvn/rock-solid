package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// commitLost ends the node's claim on the writes o's commit carried, a release's that failed or any that
// found the file gone: the lock lets go all the same, so the next holder may write past the
// committed size, and a later commit of the claim would raise the size over its bytes, or a later flush of the node's buffer write
// over them. Every handle open on the file hears of the loss, ENOSPC for space and EIO otherwise;
// with none left that could write, the mount counts it (unheard).
func (m *Machine) commitLost(o *op, errno fuseproto.Errno, out *Output) {
	if errno != ENOSPC {
		errno = EIO
	}
	if n := m.nodes[o.req.NodeID]; n != nil {
		if n.wrote {
			m.unheard(o.req.NodeID, errno)
		}
		lower(n, o.req.NodeID, 0, out)
		n.wrote = false
		m.unbuffer(n)
	}
	m.note(o, trace.FileLost, o.req.NodeID, 0)
	m.tellLoss(o, errno)
}

// Loss is a file whose acknowledged writes the mount lost once no process had it open to be told,
// and why.
type Loss struct {
	Ino   uint64
	Errno fuseproto.Errno
}

// unheard counts the loss of what was written to ino if no handle that could write is open to report
// it, and says whether so: a program that only reads need not look at the error its close returns. A
// file with several losses before the mount logs them counts once.
func (m *Machine) unheard(ino uint64, errno fuseproto.Errno) bool {
	for _, fh := range m.files {
		if h := m.handles[fh]; !m.gone && h.ino == ino && h.session == m.cfg.Session && !h.unheld && !h.readOnly {
			return false
		}
	}
	if !slices.ContainsFunc(m.losses, func(l Loss) bool { return l.Ino == ino }) {
		m.losses = append(m.losses, Loss{ino, errno})
		m.lostFiles++
	}
	return true
}

// Losses appends to dst the writes the mount lost with no process left to be told since its last call.
func (g *Mount) Losses(dst []Loss) []Loss {
	if g.m == nil {
		return dst
	}
	dst, g.m.losses = append(dst, g.m.losses...), g.m.losses[:0]
	return dst
}
