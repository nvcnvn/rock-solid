package fsclient

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Handle is a file handle the kernel holds, which a successor adopting the mount takes: its number,
// its file, the unique of the OPEN or CREATE that handed it out, without UniqueResend, Lost, set
// while the file has acknowledged writes past its committed size, which a crash loses, Wrote, set
// while it has only writes inside it, whose attributes no commit carried, and Fenced, set when it
// was opened under a session the mount has left. Failed is the unique of the FLUSH or FSYNC that
// took a Lost handle's EIO, without UniqueResend, which fails again if resent. AttrLost is the
// unique, without UniqueResend, of the last revalidation of its file that a resume dropped while
// it was in hand: the kernel discards the answer of each sent no later, which fails EIO. Unheld is set on
// one whose release the mount began, the kernel's RELEASE or its own of one the kernel never
// took, which a successor ends, Lost or Wrote too while its file has such writes, which the
// successor commits first, as no FLUSH will. Direct is set on one its open answered with direct I/O, which
// the kernel reads around its page cache. Untold is set on one that has a loss of the past to report, which a
// successor that takes its file's unsaved writes back must not clear with Lost, and Unkept on one whose
// file's writes no entry of the kept area holds, as its index was full. ODirect is set on one whose open file is
// O_DIRECT, and Undoes on one of a file a direct WRITE of failed, whose undoing by the kernel may be to come (mayUndo).
// ReadOnly is set on one opened O_RDONLY, and Gone on an Untold one whose lost bytes a cut of the file took since.
type Handle struct {
	Fh, Ino, Open, Failed, AttrLost     uint64
	Lost, Wrote, Fenced, Unheld, Direct bool
	Untold, Unkept, ODirect, Undoes     bool
	ReadOnly, Gone                      bool
}

// Sleep is where a host's suspends had brought its clocks: Slept, CLOCK_BOOTTIME less
// CLOCK_MONOTONIC, and the VMClock disruption Marker (core.Context); Known is unset for none, as
// in a state an older release wrote.
type Sleep struct {
	Slept  core.Tick
	Marker uint64
	Known  bool
}

// ResumeSleep hands a mount that resumed a predecessor's session the Sleep its predecessor's state
// carried, before the session's first SetSession.
func (g *Mount) ResumeSleep(s Sleep) { g.slept = s }

// Sleep is what the mount's state carries for a successor: where the host's suspends had brought
// its clocks when the kernel last held no attributes the mount gave before one. A resume's drop
// moves it on once written (Flush), so a successor of a crash before that drops them again.
func (g *Mount) Sleep() Sleep { return g.slept }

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
				lost := n != nil && unsaved(n)
				dst = append(dst, Handle{Fh: fh, Ino: h.ino, Unheld: true, Unkept: n != nil && n.unkept, Lost: lost, Wrote: !lost && n != nil && n.wrote && !m.plant.unheldForgets})
			}
			continue
		}
		lost := !fenced && (h.lost != 0 || n != nil && unsaved(n))
		a := Handle{Fh: fh, Ino: h.ino, Open: h.open, Failed: h.failed, Fenced: fenced, Lost: lost, Wrote: !fenced && !lost && n != nil && n.wrote, Direct: h.direct, Untold: !fenced && h.lost != 0, Unkept: !fenced && n != nil && n.unkept,
			ODirect: h.odirect, Undoes: !fenced && n != nil && n.failed, ReadOnly: h.readOnly,
			Gone: !fenced && h.gone && (n == nil || !unsaved(n) || m.cfg.Kept != nil && !n.unkept)}
		if n != nil && !fenced {
			a.AttrLost = n.attrLost
		}
		dst = append(dst, a)
	}
	for _, o := range m.ops {
		if o.req.Opcode != fuseproto.OpRelease || o.step != releaseLeft {
			continue
		}
		fenced := o.session != m.cfg.Session
		switch {
		case !fenced:
			dst = append(dst, Handle{Fh: o.req.Fh, Ino: o.req.NodeID, Unheld: true})
		case o.req.Unique != 0:
			dst = append(dst, Handle{Fh: o.req.Fh, Ino: o.req.NodeID, Fenced: true})
		}
	}
	return dst
}

// ResumeKept hands a mount that resumed a predecessor's session whose state names a generation the entries that
// count under it, their buffers taken at their places in Config.Kept, one with neither bytes nor an end where that failed, and the volume's pool: before SetGrants, as
// the node's first heartbeat then counts their blocks, and before the session's first SetSession. The pool is in the state because the machine may
// flush before the mount can read the volume's record, for a drain or a handle the predecessor was releasing.
func (g *Mount) ResumeKept(pool core.PoolID, es []Entry) {
	g.keptPool, g.kept, g.resumedKept = pool, es, true
}

// Handles appends to dst the file handles a successor adopting the mount takes (Machine.Handles). Before the mount's first
// session they are its predecessor's; one Lost in a state that names no generation, as an older release writes, is Untold, or a
// successor that reads it beside a generation would take it for writes the predecessor kept.
func (g *Mount) Handles(dst []Handle) []Handle {
	if g.m == nil {
		n := len(dst)
		dst = append(dst, g.adopted...)
		for i := range dst[n:] {
			h := &dst[n+i]
			h.Untold = h.Untold || h.Lost && !g.resumedKept
		}
		return dst
	}
	return g.m.Handles(dst)
}

// Locks appends to dst the locks a successor adopting the mount takes (Machine.Locks).
func (g *Mount) Locks(dst []Lock) []Lock {
	if g.m == nil {
		return append(dst, g.adoptedLocks...)
	}
	return g.m.Locks(dst)
}

// uncommitted reports acknowledged writes to n past its committed size, which a crash loses: one
// inside the size has its data on the chunks already, and one that syncs is acknowledged once committed.
func uncommitted(n *node) bool { return n.wrote && min(n.written, n.acked) > n.attr.Size }

// unsaved reports writes to n a crash of the daemon loses: uncommitted ones and those its buffer holds.
func unsaved(n *node) bool { return uncommitted(n) || n.holds() }

// adopt takes the handles a predecessor gave the kernel: each under the machine's session counts
// as an open of its file, which a new owner's re-registration names and the last RELEASE ends, or
// a resent OPEN or CREATE of its Open hands out again (handOut): the predecessor listed it before
// that reply, which the kernel may never have taken. A Fenced one takes session 0, which no mount
// serves under, so it fails as it did at the predecessor. A Lost or Wrote one's file commits its
// attributes, read first, at its next FLUSH or FSYNC with that request's time as its mtime: the
// predecessor's writes inside the size are on the chunks, but another node's kernel keeps its
// pages of the file across an open until its mtime changes. An Unheld one it releases at once,
// counting the loss of a Lost one whose file no process has open to hear of it, a Fenced Unheld one
// it drops.
func (m *Machine) adopt(handles []Handle, out *Output) {
	for _, a := range handles {
		if a.Lost {
			m.lose(a.Ino, EIO)
		}
		told := a.Lost || a.Untold
		if a.Fenced && a.Unheld {
			continue
		}
		if a.Fenced {
			m.handles[a.Fh] = &handle{ino: a.Ino, file: true, open: a.Open, adopted: true, direct: a.Direct}
			m.files = append(m.files, a.Fh)
			continue
		}
		n := m.node(a.Ino)
		n.heard = (told || !a.Wrote) && (n.heard || !n.wrote)
		n.sess, n.wrote, n.attrLost = m.cfg.Session, n.wrote || a.Lost || a.Wrote, max(n.attrLost, a.AttrLost)
		n.dropped, n.lossy, n.failed = true, n.lossy || told, n.failed || a.Undoes
		n.reads.add(0, 1<<64-1, 0)
		if a.Lost || a.Wrote || !m.plant.adoptedTrusted {
			n.unknown = true
		}
		if n.opens++; n.opens == 1 {
			m.held = append(m.held, a.Ino)
		}
		m.handles[a.Fh] = &handle{ino: a.Ino, session: m.cfg.Session, file: true, lost: lostErr(told), open: a.Open, failed: a.Failed, adopted: true, released: a.Unheld, direct: a.Direct, odirect: a.ODirect, readOnly: a.ReadOnly, gone: told && a.Gone}
		m.files = append(m.files, a.Fh)
	}
	m.changed = true
	for _, ino := range m.held {
		var lost uint64
		if m.nodes[ino].lossy {
			lost = 1
		}
		m.note(&op{under: m.cfg.Session}, trace.FileAdopted, ino, lost)
	}
	for _, a := range handles {
		if a.Unheld && !a.Fenced {
			m.handles[a.Fh].unheld = true
			if a.Lost {
				m.unheard(a.Ino, EIO)
			}
			m.unheld(a.Fh, out)
		} else if n := m.nodes[a.Ino]; !a.Fenced && n.wrote && !n.lossy {
			m.wroteUnsynced(n, a.Ino, a.Fh)
		}
	}
}

// adoptKept is adopt for a predecessor that kept its write-back buffers, with es what their entries hold: each file
// goes on with what it owed, and none of its handles lost it. A handle is Lost while its file has unsaved writes, which are lost
// only if the index had no place for them (Unkept). With no entry otherwise, the predecessor flushed or
// committed them and died before its state said so. A handle's loss of before is not the file's again: one no FSYNC reported is in the
// state's own list (adoptUnreported).
// It returns the entries whose writes are lost, for dropKept: all if ended says that the predecessor's session is; one
// whose bytes the area no longer had, which holds neither bytes nor an end; and one of a file no handle of the session is open on, as that open is
// what keeps the owner from freeing the chunks a flush would bring back.
func (m *Machine) adoptKept(handles []Handle, es []Entry, ended bool, out *Output) (drop []Entry) {
	open, broken := map[uint64]bool{}, map[uint64]bool{}
	for _, a := range handles {
		open[a.Ino] = open[a.Ino] || !a.Fenced
	}
	for _, e := range es {
		if none := !e.Holds() && e.End == 0; none || (ended || !open[e.Ino]) && !m.plant.endedKept {
			drop, broken[e.Ino] = append(drop, e), none
			continue
		}
		n := m.node(e.Ino)
		n.entry, n.wrote, n.claim, n.shift = e, true, claim{written: e.End, acked: e.End, wctime: e.Ctime}, e.Shift
		if m.plant.entryNoCtime {
			n.wctime = 1<<63 - 1
		}
		for i, s := range e.Spans {
			if s.Buf == core.NoBuf {
				break
			}
			if i > 0 {
				m.launch(e.Ino, n, out)
			}
			n.wb = m.keptSpan(s)
		}
	}
	handles = slices.Clone(handles)
	for i := range handles {
		a := &handles[i]
		n := m.nodes[a.Ino]
		kept := n != nil && n.wrote
		a.Wrote, a.Lost = a.Wrote || a.Lost || kept, a.Lost && a.Unkept && !kept || broken[a.Ino]
		a.Gone = a.Gone && !a.Lost
	}
	m.adopt(handles, out)
	return drop
}

// keptSpan is the buffer of bytes s a predecessor left.
func (m *Machine) keptSpan(s Span) wbuf {
	m.wbBytes += int(s.Size)
	return wbuf{buf: s.Buf, size: int(s.Size), at: s.At, base: s.Base, hi: s.Hi, charged: blocks(s.Base, s.Hi)}
}

// dropKept drops the entries es a successor may not flush, once it has taken the rest of the state: the losses are
// told, and their entries void where the session ended, in one state write before an entry or a buffer goes. A file no process has open to hear
// of its loss is counted (unheard).
func (m *Machine) dropKept(es []Entry, ended bool) {
	if !ended && len(es) == 0 {
		return
	}
	for _, e := range es {
		m.lose(e.Ino, EIO)
		if !slices.ContainsFunc(m.files, func(fh uint64) bool { return m.handles[fh].ino == e.Ino && !m.handles[fh].unheld }) {
			m.unheard(e.Ino, EIO)
		}
	}
	if ended {
		m.newGeneration()
	}
	if m.tellNow(); m.halted {
		return
	}
	for i := range es {
		e := &es[i]
		m.cfg.Kept.Clear(e)
		for _, s := range e.Spans {
			if s.Buf != core.NoBuf {
				m.cfg.Grants.Flushed(m.cfg.Pool, blocks(s.Base, s.Hi))
				m.cfg.Kept.Free(s.Buf)
			}
		}
	}
}

// lost is the errno of a FLUSH or FSYNC on a handle whose acknowledged writes were lost, 0 if
// none: a failed flush's, or EIO for writes the predecessor lost. It fails the request once, as a
// kernel reports a lost writeback once to each open file, at its next fsync or close, and again,
// EIO, when resent: a crash may have cut that reply after the state that cleared Lost. One a FLUSH
// reported still fails the handle's next FSYNC: that FLUSH may be of a copy of the descriptor in
// another process, whose exit read no error (owes).
// The resent one reports writes lost at that crash too, as a kernel folds every writeback error
// before an fsync returns into its EIO, so the handle is Lost no more. A WRITE does not fail: the
// kernel drops its error when an earlier part of the same call was written, as one the
// predecessor answered before its crash is. One that syncs with no FSYNC behind it does (lostToWrite).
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
	case h.failed != u && h.lost == 0 && (h.owes == 0 || r.Opcode == fuseproto.OpFlush):
		return 0
	}
	e := cmp.Or(h.lost, h.owes, EIO)
	if r.Opcode == fuseproto.OpFsync {
		h.owes = 0
		m.reported(h.ino)
	} else if h.lost != 0 && !h.gone {
		h.owes = h.lost
	}
	h.lost, h.gone, h.failed, m.changed = 0, false, u, true
	if m.plant.lossKept {
		h.lost = e
	}
	return e
}

// lostToWrite is lost for r, the FSYNC a WRITE goes on as (syncWrite): that WRITE's error is the report.
// Through a direct handle a loss that came since its open may meet the call between two of its WRITEs,
// and the kernel then returns the bytes before and drops the error (fuse_direct_io): so that one counts
// as a FLUSH's does, and the handle's next sync fails too. One from before the open meets a call's first.
func (m *Machine) lostToWrite(r *fuseproto.Request) fuseproto.Errno {
	if !m.syncsAlone(r) {
		return 0
	}
	f := *r
	if h := m.handles[r.Fh]; h != nil && h.direct && (h.lost != 0 || h.failed == r.Unique&^fuseproto.UniqueResend) {
		f.Opcode = fuseproto.OpFlush
	}
	return m.lost(&f)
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
// successor releases it too: no RELEASE of it would reach one. It commits what the file owes though
// others have it open, as the RELEASE of a handle that could write does.
func (m *Machine) unheld(fh uint64, out *Output) {
	h := m.handles[fh]
	h.unheld, m.changed = true, true
	o := m.newOp()
	o.req.Opcode, o.req.NodeID, o.req.Fh, o.req.Flags = fuseproto.OpRelease, h.ino, fh, openWrites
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

// Locks appends to dst the locks a successor adopting the mount takes: each owner's ranges, but an
// owner's whose release the mount began itself, for a close the kernel may have had answered, and
// one of Owner 0 for each file none of them names.
func (m *Machine) Locks(dst []Lock) []Lock {
	for _, fl := range m.locks {
		n := len(dst)
		for _, w := range fl.owners {
			if slices.ContainsFunc(m.ops, func(o *op) bool { return releasing(o, fl, w.id) }) {
				continue
			}
			for _, r := range w.ranges {
				dst = append(dst, Lock{Ino: fl.ino, Owner: w.id, Fh: w.fh, PID: w.pid, Start: r.start, End: r.end, Mode: fl.kind | r.mode})
			}
		}
		if len(dst) == n {
			dst = append(dst, Lock{Ino: fl.ino, Mode: fl.kind})
		}
	}
	dst = append(dst, m.leftLocks...)
	return dst
}

// PlantLocksDropped plants a daemon that adopts no lock of its predecessor's, before the mount's first session. For the
// runs of other packages.
func (g *Mount) PlantLocksDropped() { g.plant.locksDropped = true }

// PlantLeftLocksKept plants a mount that goes on refusing changes for a lock of a session it left once its process let go,
// before the mount's first session. For the runs of other packages.
func (g *Mount) PlantLeftLocksKept() { g.plant.leftSticks = true }

// adoptLocks takes the locks a predecessor listed (Locks), then settles each file's key: the
// predecessor's last change of it may have applied or not, so the key is read back, and set to
// the strongest mode the owners hold.
func (m *Machine) adoptLocks(locks []Lock, out *Output) {
	if m.plant.locksDropped {
		return
	}
	for _, l := range locks {
		if l.Left {
			m.leave([]Lock{l})
			continue
		}
		fl := m.fileLocks(l.Ino, l.Mode&meta.LockFlock, true)
		fl.adopted, fl.unsure = true, true
		if l.Owner == 0 {
			continue
		}
		i := fl.owner(l.Owner)
		if i < 0 {
			i = len(fl.owners)
			fl.owners = append(fl.owners, lockOwner{id: l.Owner, fh: l.Fh, pid: l.PID})
		}
		fl.owners[i].ranges = append(fl.owners[i].ranges, lockRange{l.Start, l.End, l.Mode &^ meta.LockFlock})
	}
	for _, fl := range slices.Clone(m.locks) {
		m.lockOp(fl.ino, 0, fl.kind, out)
	}
}

// incListed wakes the unlocks of predecessors' locks that wait for a session table listing the
// mount's incarnation, once the node holds one.
func (m *Machine) incListed(out *Output) {
	m.incWait = false
	for _, fl := range slices.Clone(m.locks) {
		if fl.adopted {
			m.wake(fl, out)
		}
	}
}

// beforeListing reports whether o lowers fl's adopted key, to none or to shared, before the node
// holds a table listing the mount's incarnation, whose version FS.Unlock and FS.Lock raise the
// lock floor to.
func (m *Machine) beforeListing(o *op, fl *fileLocks) bool {
	switch {
	case !fl.adopted || m.incAt != 0:
		return false
	case o.lmode == 0:
		return !m.plant.releaseFloorEarly
	}
	return o.lmode < fl.key
}

// waitListing has o wait for that table. A kernel request that leaves the key shared is answered
// at once, since the key, stronger than its owners need, still covers them: a settle waits in its
// place and lowers the key once the table comes, so only other sessions wait. Not on an unsure
// key: the predecessor's late unlock may still delete it, until a request rewrites it.
func (m *Machine) waitListing(o *op, fl *fileLocks, out *Output) {
	m.incWait = true
	busy := fl.busy == o
	if busy {
		fl.busy, o.step = nil, 0
	}
	if o.lmode == 0 || o.req.Unique == 0 || fl.unsure {
		fl.waiting = slices.Insert(fl.waiting, 0, o)
		if busy {
			m.wake(fl, out)
		}
		return
	}
	m.granted(o, fl, false, out)
	if busy {
		m.wake(fl, out)
	}
	if !m.plant.settleLost {
		m.lockOp(fl.ino, 0, fl.kind, out)
	}
}

// overtakes reports whether o may not be granted its lock yet, as an unlock of its owner still in hand on fl, wherever that waits, would
// drop it: an older one, or a younger one of a close, whose process may have been told that the close is done.
func (m *Machine) overtakes(o *op, fl *fileLocks) bool {
	older := true
	for _, p := range m.ops {
		switch {
		case p == o:
			older = false
		case p.ended || !unlocking(p, fl, o.req.LockOwner):
		case older, p.req.Unique == 0 && lockMode(o.req.Lock.Type) != 0:
			return true
		}
	}
	return false
}
