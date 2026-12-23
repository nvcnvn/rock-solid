package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// commitLost ends the node's claim on the writes a release's failed commit, o, carried: the lock
// lets go all the same, so the next holder may write past the committed size, and a later commit
// of the claim would raise the size over its bytes, or a later flush of the node's buffer write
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

// Unreported is a loss of acknowledged writes to Ino that no FSYNC reported: the file's, which every
// handle opened until one does takes, or, with Fh set, the one that handle's next FSYNC fails with.
type Unreported struct {
	Ino, Fh uint64
}

// Told is the Fh of an entry for a file an FSYNC reported the loss of while a handle of it is yet to
// be told (Handle.Lost), so that a successor takes that handle for no new loss of the file.
const Told = 1<<64 - 1

// MaxUnreported bounds the files whose losses wait for an FSYNC, the oldest let go of first: a
// deleted file's waits for ever.
const MaxUnreported = 1 << 16

// lose notes that acknowledged writes to ino were lost, e the errno. The loss is the file's until an
// FSYNC fails with it, as Linux keeps a writeback error no fsync has seen for the files opened after
// it (errseq_sample): the program that syncs a file, such as PostgreSQL's checkpointer, need not have
// had it open when another process's write was lost.
func (m *Machine) lose(ino uint64, e fuseproto.Errno) {
	m.changed = true
	if i := m.unreportedOf(ino); i >= 0 {
		m.unreported[i].Errno = e
		return
	}
	if len(m.unreported) == MaxUnreported {
		m.unreported = slices.Delete(m.unreported, 0, 1)
	}
	m.unreported = append(m.unreported, Loss{ino, e})
}

func (m *Machine) unreportedOf(ino uint64) int {
	return slices.IndexFunc(m.unreported, func(l Loss) bool { return l.Ino == ino })
}

// owe has h, which an open of ino hands out, fail its next FSYNC with a loss of the file no FSYNC
// reported yet. Its reads and its close do not fail: it never held the lost bytes.
func (m *Machine) owe(h *handle, ino uint64) {
	if i := m.unreportedOf(ino); i >= 0 && !m.plant.lateFsyncClean {
		h.owes = m.unreported[i].Errno
	}
}

// reported ends the wait of ino's loss, which an FSYNC fails with. A FLUSH does not end it: close(2)'s
// error goes unread by many programs, and by a process's exit, as NFS's close reports a writeback
// error without marking it seen (nfs_file_flush).
func (m *Machine) reported(ino uint64) {
	if i := m.unreportedOf(ino); i >= 0 {
		m.unreported, m.changed = slices.Delete(m.unreported, i, i+1), true
	}
}

// refusedSync takes r, a request a handle of a session the mount left fails: an FSYNC reports with that
// error what the file lost.
func (m *Machine) refusedSync(r *fuseproto.Request) {
	if r.Opcode == fuseproto.OpFsync {
		m.reported(r.NodeID)
	}
}

// dropped notes what the end of the mount's session takes from n, file ino.
func (m *Machine) dropped(n *node, ino uint64) {
	if n.wrote {
		m.unheard(ino, EIO)
	}
	if unsaved(n) {
		n.lossy = true
		m.lose(ino, EIO)
	}
}

// Unreported appends to dst the losses no FSYNC reported, which a successor takes.
func (m *Machine) Unreported(dst []Unreported) []Unreported {
	for _, l := range m.unreported {
		dst = append(dst, Unreported{Ino: l.Ino})
	}
	for _, fh := range m.files {
		h := m.handles[fh]
		if h.session != m.cfg.Session || h.unheld {
			continue
		}
		if h.owes != 0 {
			dst = append(dst, Unreported{Ino: h.ino, Fh: fh})
		}
		if told := (Unreported{h.ino, Told}); h.lost != 0 && m.unreportedOf(h.ino) < 0 && !unsaved(m.nodes[h.ino]) && !slices.Contains(dst, told) {
			dst = append(dst, told)
		}
	}
	return dst
}

func (m *Machine) adoptUnreported(ls []Unreported) {
	for _, l := range ls {
		if l.Fh == 0 {
			m.lose(l.Ino, EIO)
		} else if l.Fh == Told {
			m.reported(l.Ino)
		} else if h := m.handles[l.Fh]; h != nil && h.ino == l.Ino {
			h.owes = EIO
		}
	}
}

// ResumeUnreported hands a mount that resumed a predecessor's session the losses the state carried
// (Unreported), before the session's first SetSession.
func (g *Mount) ResumeUnreported(ls []Unreported) { g.unreported = ls }

// Unreported appends to dst the losses a successor adopting the mount takes (Machine.Unreported).
func (g *Mount) Unreported(dst []Unreported) []Unreported {
	if g.m == nil {
		return append(dst, g.unreported...)
	}
	return g.m.Unreported(dst)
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
