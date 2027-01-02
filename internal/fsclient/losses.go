package fsclient

import (
	"container/list"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// commitLost ends the node's claim on the writes o's commit carried, a release's that failed or any that
// found the file gone: the lock lets go all the same, so the next holder may write past the
// committed size, and a later commit of the claim would raise the size over its bytes, or a later flush of the node's buffer write
// over them. Every handle open on the file hears of the loss, ENOSPC for space and EIO otherwise;
// with none left that could write, the mount counts it (unheard). Of writes a predecessor gave as lost
// each handle heard or is to hear (adopt), so those are told and counted no second time.
func (m *Machine) commitLost(o *op, errno fuseproto.Errno, out *Output) {
	if errno != ENOSPC {
		errno = EIO
	}
	n := m.nodes[o.req.NodeID]
	told := n != nil && n.wrote && n.heard
	if n != nil && n.wrote && !told {
		m.unheard(o.req.NodeID, errno)
	}
	if !told {
		m.tellLoss(o, errno)
	}
	if !m.plant.clearedUntold {
		m.tellNow()
	}
	if n != nil {
		lower(n, o.req.NodeID, 0, out)
		n.wrote = false
		m.unbuffer(n)
	}
	m.note(o, trace.FileLost, o.req.NodeID, 0)
}

// Unreported is a loss of acknowledged writes to Ino that no FSYNC reported: the file's, which every
// handle opened until one does takes, or, with Fh set, the one that handle's next FSYNC fails with.
type Unreported struct {
	Ino, Fh uint64
}

// Told is the Fh of an entry for a file an FSYNC reported the loss of while a handle of it is yet to
// be told (Handle.Lost), so that a successor takes that handle for no new loss of the file.
const Told = 1<<64 - 1

// Heard is the Fh of an entry for a file whose writes no commit carried (Handle.Wrote) are all ones its handles heard
// the loss of already or are to hear of (Handle.Lost), so that a successor whose commit of them fails tells and counts
// it no second time. A release that knows no such entry takes it for one of a handle that is not there.
const Heard = 1<<64 - 2

// Doubtful is what a successor takes of ls, losses that may be an earlier state's: one told already may be told again,
// where a Told or a Heard of then would hide the loss of a write since.
func Doubtful(ls []Unreported) []Unreported {
	return slices.DeleteFunc(ls, func(l Unreported) bool { return l.Fh == Told || l.Fh == Heard })
}

// MaxUnreported bounds the files whose losses wait for an FSYNC, the oldest let go of first: a
// deleted file's waits for ever.
const MaxUnreported = 1 << 16

// lose notes that acknowledged writes to ino were lost, e the errno. The loss is the file's until an
// FSYNC fails with it, as Linux keeps a writeback error no fsync has seen for the files opened after
// it (errseq_sample): the program that syncs a file, such as PostgreSQL's checkpointer, need not have
// had it open when another process's write was lost.
func (m *Machine) lose(ino uint64, e fuseproto.Errno) {
	m.changed = true
	if l := m.unreported.of(ino); l != nil {
		l.errno = e
		return
	}
	if len(m.unreported.at) == MaxUnreported {
		m.unreported.drop(m.unreported.oldest())
		m.forgotten++
	}
	m.unreported.add(unreported{ino: ino, errno: e})
}

// owe has h, which an open of ino hands out, fail its next FSYNC with a loss of the file no FSYNC
// reported yet. Its close does not fail: it never held the lost bytes.
func (m *Machine) owe(h *handle, ino uint64) {
	if l := m.unreported.of(ino); l != nil && !m.plant.lateFsyncClean {
		h.owes = l.errno
		m.node(ino).lossy = true
	}
}

// unreadable is the errno a read of ino through h, nil for none, fails with, 0 if none: it lost writes no FSYNC reported,
// or h is not told of a loss since reported.
// What the chunks hold is from before them, and a program that changes such bytes and writes them back
// makes the loss its own: PostgreSQL logs the whole old page with its change, and replaying that log
// drops the lost change even once a checkpoint's fsync failed.
func (m *Machine) unreadable(ino uint64, h *handle) fuseproto.Errno {
	var e fuseproto.Errno
	if l := m.unreported.of(ino); l != nil && !m.plant.lateReadServed {
		if l.refused == 0 {
			m.losses = append(m.losses, Loss{Ino: ino, Errno: l.errno, Unread: true})
		}
		l.refused, e = max(m.tick, 1), l.errno
		if m.looksAt == 0 {
			m.looksAt = m.tick + lookAgain
		}
	}
	switch {
	case h == nil:
	case h.lost != 0 && !h.gone:
		e = h.lost
	case e == 0 && m.unsynced(h):
		e = h.owes
	}
	return e
}

// sizeless is the errno ino's size fails with through handle fh, or 0: writes that extended the file may
// be among the lost ones, and a program that adds a block at the size from before them writes over what
// they held. PostgreSQL does, by lseek(SEEK_END), and its log then empties the block of the committed
// rows. The GETATTR of an fstat or a stat names no handle, as the one of an open's permission check
// (fuse_perm_getattr), which must work for an fsync to report the loss, so those get that size.
// A handle not told of a loss since reported gets no size either. It counts the refusal, as unreadable.
func (m *Machine) sizeless(ino, fh uint64) fuseproto.Errno { return m.unreadable(ino, m.handles[fh]) }

// toTell reports whether h has yet to be told of a loss of bytes its file may still lack: none once a cut took them (gone),
// nor is there anybody to tell once it is closed (unheld).
func (m *Machine) toTell(h *handle) bool {
	return !h.unheld && (h.lost != 0 && !h.gone || m.unsynced(h))
}

// unsynced reports whether h, opened before an FSYNC through another handle reported the file's loss, or
// told by a FLUSH alone, still waits for its own to: until then its reads and its size fail. The
// process that got the error stops, as PostgreSQL's checkpointer panics, but not yet the others that
// had the file open, which could still build on the old bytes.
func (m *Machine) unsynced(h *handle) bool {
	return h.owes != 0 && !m.plant.reportTellsAll && !m.plant.lateReadServed
}

// unreadableFiles appends to dst the files a read failed of lately, as of now (unreadable).
func (m *Machine) unreadableFiles(now core.Tick, dst []uint64) []uint64 {
	for l := range m.unreported.all {
		if l.refused != 0 && now < l.refused+unreadFor && len(dst) < ops.MaxMountLines && !slices.Contains(m.unnamed, l.ino) {
			dst = append(dst, l.ino)
		}
	}
	return dst
}

// reported ends the wait of ino's loss, which an FSYNC fails with. A FLUSH does not end it: close(2)'s
// error goes unread by many programs, and by a process's exit, as NFS's close reports a writeback
// error without marking it seen (nfs_file_flush).
func (m *Machine) reported(ino uint64) {
	if m.unreported.of(ino) != nil {
		m.unreported.drop(ino)
		m.changed = true
	}
}

// PlantLeftForgetsLoss plants a mount that notes no loss as its session ends, before its first session. For the runs of
// other packages.
func (g *Mount) PlantLeftForgetsLoss() { g.plant.leftForgetsLoss = true }

// nameGone lets go of the loss of ino, whose last name was removed, once no handle can read the file still,
// nor one that an open under way may yet hand out (closedUnnamed).
func (m *Machine) nameGone(ino uint64) {
	if m.unreported.of(ino) != nil && (slices.ContainsFunc(m.files, func(fh uint64) bool { return m.handles[fh].ino == ino && !m.handles[fh].unheld }) ||
		slices.ContainsFunc(m.ops, func(o *op) bool {
			return o.req.Opcode == fuseproto.OpOpen && o.req.NodeID == ino || o.req.Opcode == fuseproto.OpCreate && o.child == ino
		})) {
		if !slices.Contains(m.unnamed, ino) {
			m.unnamed = append(m.unnamed, ino)
		}
		return
	}
	m.reported(ino)
	m.unnamed = slices.DeleteFunc(m.unnamed, func(i uint64) bool { return i == ino })
}

// closedUnnamed lets go of the losses of files with no name left that waited for the end of a handle or an open.
func (m *Machine) closedUnnamed() {
	for _, ino := range slices.Clone(m.unnamed) {
		m.nameGone(ino)
	}
}

// lookAgain is how long between two looks at a file the facts name for a loss.
const lookAgain = core.Tick(30_000_000)

// lookForNames asks the owners, every lookAgain, whether the files the facts name for a loss still have a name: one
// another node deleted, nobody can sync.
func (m *Machine) lookForNames(out *Output) {
	if m.looksAt == 0 || m.tick < m.looksAt {
		return
	}
	m.looksAt = 0
	if named := m.unreadableFiles(m.tick, nil); len(named) > 0 {
		m.looksAt = m.tick + lookAgain
		m.lookFor(named, out)
	}
}

// lookFor has one read after another ask whether each of inos still has a name, and lets go of the loss of one that has none.
func (m *Machine) lookFor(inos []uint64, out *Output) {
	if len(m.toLook) > 0 || len(inos) == 0 {
		return
	}
	m.toLook = inos
	o := m.newOp()
	o.req.Opcode = opLostName
	m.run(o, out)
}

// lookedFor takes the answer o has, if any, and asks for the next file.
func (m *Machine) lookedFor(o *op, out *Output) {
	if o.step == 1 {
		var a meta.Attr
		if ino := m.toLook[0]; o.errno == 0 && (!o.got[0].ok || meta.DecodeAttr(o.got[0].v, &a) == nil && a.Nlink == 0) {
			m.nameGone(ino)
		}
		m.toLook = m.toLook[1:]
	}
	o.step, o.errno, o.vbuf = 0, 0, o.vbuf[:0]
	if len(m.toLook) == 0 {
		m.done(o)
		return
	}
	o.step = 1
	m.get(o, 0, m.toLook[0], meta.InodeAttr, nil, out)
}

// removedBefore looks for the file a removal took that a predecessor made and its record answered for: that does not say which.
func (m *Machine) removedBefore(out *Output) {
	var inos []uint64
	for l := range m.unreported.all {
		inos = append(inos, l.ino)
	}
	m.lookFor(inos, out)
}

// lossGone ends what an FSYNC of ino's handles owes and the failing of their reads, once the file was cut to
// no bytes: what was lost is not in it any more.
func (m *Machine) lossGone(ino uint64) {
	m.reported(ino)
	if n := m.nodes[ino]; n == nil || !n.lossy {
		return
	}
	for _, fh := range m.files {
		if h := m.handles[fh]; h.ino == ino && (h.owes != 0 || h.lost != 0) {
			h.owes, h.gone, m.changed = 0, h.lost != 0, true
		}
	}
}

// refusedSync takes o, a request a handle of a session the mount left fails: an FSYNC reports with that
// error what the file lost, and so does a WRITE that syncs, but through a direct handle (lostToWrite).
func (m *Machine) refusedSync(o *op) {
	h := m.handles[o.req.Fh]
	write := o.write || o.req.Opcode == fuseproto.OpWrite
	if write && !o.copy && m.syncsAlone(&o.req) && (h == nil || !h.direct) || !write && o.req.Opcode == fuseproto.OpFsync {
		m.reported(o.req.NodeID)
	}
}

// dropped notes what the end of the mount's session takes from n, file ino.
func (m *Machine) dropped(n *node, ino uint64) {
	if n.wrote && !n.heard {
		m.unheard(ino, EIO)
	}
	if unsaved(n) {
		n.lossy = true
		if !m.plant.leftForgetsLoss {
			m.lose(ino, EIO)
		}
	}
}

// Unreported appends to dst the losses no FSYNC reported, which a successor takes.
func (m *Machine) Unreported(dst []Unreported) []Unreported {
	for l := range m.unreported.all {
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
		if h.lost != 0 && m.unreported.of(h.ino) == nil && !unsaved(m.nodes[h.ino]) {
			dst = append(dst, Unreported{h.ino, Told})
		}
	}
	for _, ino := range m.held {
		if n := m.nodes[ino]; n.wrote && n.heard {
			dst = append(dst, Unreported{ino, Heard})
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
		} else if l.Fh == Heard {
			if n := m.nodes[l.Ino]; n != nil {
				n.heard = n.wrote && n.entry.Index == 0 // A write since the state has an entry, and nobody heard of its loss.
			}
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

// Forgotten is how many losses no FSYNC reported the mount let go of since it started, as it keeps
// those of MaxUnreported files: no fsync reports one of them, and no read fails for it.
func (g *Mount) Forgotten() uint64 {
	if g.m == nil {
		return 0
	}
	return g.m.forgotten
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

// unreportedList is the losses no FSYNC reported, oldest first, and where each file's is: one crash can
// lose the writes of every file open. walked counts the losses all went over.
type unreportedList struct {
	order  list.List
	at     map[uint64]*list.Element
	walked uint64
}

func (l *unreportedList) of(ino uint64) *unreported {
	if e := l.at[ino]; e != nil {
		return e.Value.(*unreported)
	}
	return nil
}

func (l *unreportedList) add(u unreported) {
	if l.at == nil {
		l.at = map[uint64]*list.Element{}
	}
	l.at[u.ino] = l.order.PushBack(&u)
}

func (l *unreportedList) drop(ino uint64) {
	l.order.Remove(l.at[ino])
	delete(l.at, ino)
}

func (l *unreportedList) oldest() uint64 { return l.order.Front().Value.(*unreported).ino }

func (l *unreportedList) all(yield func(*unreported) bool) {
	for e := l.order.Front(); e != nil; e = e.Next() {
		if l.walked++; !yield(e.Value.(*unreported)) {
			return
		}
	}
}

// unreadFor is how long after a read failed for a loss the mount's facts name the file. One nobody
// reads troubles nobody.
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
