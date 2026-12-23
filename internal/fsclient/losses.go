package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/ops"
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
		m.unreported[i].errno = e
		return
	}
	if len(m.unreported) == MaxUnreported {
		m.unreported = slices.Delete(m.unreported, 0, 1)
	}
	m.unreported = append(m.unreported, unreported{ino: ino, errno: e})
}

func (m *Machine) unreportedOf(ino uint64) int {
	return slices.IndexFunc(m.unreported, func(l unreported) bool { return l.ino == ino })
}

// owe has h, which an open of ino hands out, fail its next FSYNC with a loss of the file no FSYNC
// reported yet. Its close does not fail: it never held the lost bytes.
func (m *Machine) owe(h *handle, ino uint64) {
	if i := m.unreportedOf(ino); i >= 0 && !m.plant.lateFsyncClean {
		h.owes = m.unreported[i].errno
		m.node(ino).lossy = true
	}
}

// unreadable reports whether a read of ino fails, through any handle: it lost writes no FSYNC reported.
// What the chunks hold is from before them, and a program that changes such bytes and writes them back
// makes the loss its own: PostgreSQL logs the whole old page with its change, and replaying that log
// drops the lost change even once a checkpoint's fsync failed.
func (m *Machine) unreadable(ino uint64) bool {
	i := m.unreportedOf(ino)
	if i < 0 || m.plant.lateReadServed {
		return false
	}
	l := &m.unreported[i]
	if l.refused == 0 {
		m.losses = append(m.losses, Loss{Ino: ino, Errno: l.errno, Unread: true})
	}
	l.refused = max(m.tick, 1)
	return true
}

// sizeless is the errno ino's size fails with through handle fh, or 0: writes that extended the file may
// be among the lost ones, and a program that adds a block at the size from before them writes over what
// they held. PostgreSQL does, by lseek(SEEK_END), and its log then empties the block of the committed
// rows. The GETATTR of an fstat or a stat names no handle, as the one of an open's permission check
// (fuse_perm_getattr), which must work for an fsync to report the loss, so those get that size.
// A handle not told of a loss since reported gets no size either. It counts the refusal, as unreadable.
func (m *Machine) sizeless(ino, fh uint64) fuseproto.Errno {
	h := m.handles[fh]
	switch {
	case h != nil && h.lost != 0:
		return h.lost
	case m.unreadable(ino) || h != nil && m.unsynced(h):
		return EIO
	}
	return 0
}

// unsynced reports whether h, opened before an FSYNC through another handle reported the file's loss, or
// told by a FLUSH alone, still waits for its own to: until then its reads and its size fail. The
// process that got the error stops, as PostgreSQL's checkpointer panics, but not yet the others that
// had the file open, which could still build on the old bytes.
func (m *Machine) unsynced(h *handle) bool {
	return h.owes != 0 && !m.plant.reportTellsAll && !m.plant.lateReadServed
}

// unreadFiles appends to dst the files a read failed of lately, as of now (unreadable).
func (m *Machine) unreadFiles(now core.Tick, dst []uint64) []uint64 {
	for _, l := range m.unreported {
		if l.refused != 0 && now < l.refused+unreadFor && len(dst) < ops.MaxMountLines {
			dst = append(dst, l.ino)
		}
	}
	return dst
}

// reported ends the wait of ino's loss, which an FSYNC fails with. A FLUSH does not end it: close(2)'s
// error goes unread by many programs, and by a process's exit, as NFS's close reports a writeback
// error without marking it seen (nfs_file_flush).
func (m *Machine) reported(ino uint64) {
	if i := m.unreportedOf(ino); i >= 0 {
		m.unreported, m.changed = slices.Delete(m.unreported, i, i+1), true
	}
}

// lossGone ends what an FSYNC of ino's handles owes and the failing of their reads, once the file was cut to
// no bytes or its last name removed: what was lost is not in it any more.
func (m *Machine) lossGone(ino uint64) {
	m.reported(ino)
	for _, fh := range m.files {
		if h := m.handles[fh]; h.ino == ino && h.owes != 0 {
			h.owes, m.changed = 0, true
		}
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
		dst = append(dst, Unreported{Ino: l.ino})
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
			m.node(l.Ino).lossy = true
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
// and why, or, Unread, one a read failed of as no FSYNC reported what it lost.
type Loss struct {
	Ino    uint64
	Errno  fuseproto.Errno
	Unread bool
}

// unreported is a file's loss no FSYNC reported: errno what it fails with, and refused when a read
// last failed for it, 0 for none.
type unreported struct {
	ino     uint64
	errno   fuseproto.Errno
	refused core.Tick
}

// unreadFor is how long after a read failed for a loss the mount's facts name the file. One nobody
// reads troubles nobody, as one deleted since on another node.
const unreadFor = core.Tick(600_000_000)

// unheard counts the loss of what was written to ino if no handle that could write is open to report
// it, and says whether so: a program that only reads need not look at the error its close returns. A
// file with several losses before the mount logs them counts once.
func (m *Machine) unheard(ino uint64, errno fuseproto.Errno) bool {
	for _, fh := range m.files {
		if h := m.handles[fh]; !m.gone && h.ino == ino && h.session == m.cfg.Session && !h.unheld && !h.readOnly {
			return false
		}
	}
	if !slices.ContainsFunc(m.losses, func(l Loss) bool { return l.Ino == ino && !l.Unread }) {
		m.losses = append(m.losses, Loss{Ino: ino, Errno: errno})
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
