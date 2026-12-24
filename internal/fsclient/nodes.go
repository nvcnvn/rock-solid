package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// node is what the machine knows of an inode.
type node struct {
	// attr is what the owner stored, its size and ctime by one Txn: a drain keeps a write sent under a truncate's
	// ctime or a later one, so a ctime made here, or an older size beside a newer ctime, hides the cut from it.
	attr meta.Attr
	// parent is a directory's, read with its attributes.
	parent uint64
	// last is the sequence of the last request read for the inode, changed that of the machine's
	// last change of its attributes, and given the last sequence read when the machine gave the
	// kernel its attributes with a timeout.
	last    uint64
	changed uint64
	given   uint64
	lookups uint64
	// opens is its handles opened under session sess.
	opens int
	sess  uint64
	// attrLost is the unique, without UniqueResend, of the last revalidation of the file a resume
	// dropped while it was resent (Mount.Resumed); 0 if none.
	attrLost uint64
	// opened is the attributes its last open saw, which say whether the kernel's pages are current.
	opened meta.Attr
	// written is the end of the writes acknowledged since the size was last committed; wrote and
	// lastWrite say whether there were any and the wall-clock time the last was sent. writes counts
	// every write acknowledged, which a commit compares: one sent before the last can be
	// acknowledged after it. wctime is the ctime of the attributes the node sent
	// the write that written is the end of under: a drain cuts one sent before its truncate.
	// acked is the end of those answered: a WRITE that syncs counts from when its bytes landed, before
	// its answer.
	written uint64
	acked   uint64
	wctime  int64
	wrote   bool
	// heard says that every such write is one a predecessor gave as lost (Handle.Lost), of which the handles hear already.
	heard     bool
	lastWrite int64
	writes    uint64
	// step is how many chunks its next raise of the allocation adds, raised what written was at its last, or the least since.
	step, raised uint64
	// dropped is set once a reply may have dropped the kernel's pages of it (dropping); reads then
	// holds the bytes the READs received since the last write-through WRITE asked for. size and
	// mtime are what the kernel holds, as the replies and its own writes set them, unless it
	// discarded one, and top the latest mtime a reply showed it since a SETATTR's; reported is an
	// mtime the kernel was shown past the stored one, and past 0, which stands for none. hidden says only reads were shown it, so
	// a stat is given the stored one; owed that they still are, with no timeout, as the kernel may
	// hold pages from before a change that left the stored mtime where it was (unseen).
	dropped bool
	reads   span
	// lossy is set once a handle of it took a loss, until an open finds none untold.
	lossy    bool
	size     uint64
	mtime    int64
	top      int64
	reported int64
	hidden   bool
	owed     bool
	// busy is the request changing its attributes; queue waits for it. draining holds every
	// WRITE behind busy while an owner's drain of the file runs.
	busy     *op
	queue    []*op
	draining bool
	// lowered is the sequence at which the node last took attributes another node changed, or
	// truncated the file itself, and cleared one past that of the last read sent that found the
	// file's purge entry absent: while cleared is not past lowered, an extension waits for the
	// purge a truncate the node took may have left pending.
	lowered, cleared uint64
	// taken is the sequence at which the node last took attributes, a fetch's or its own Txn's.
	taken uint64
	// xattrs are the heads of the xattrs read with its attributes, held in xbuf until xUntil;
	// xall says they are all of them.
	xattrs []meta.KV
	xbuf   []byte
	xUntil core.Tick
	xall   bool
	wb     wbuf
	// appendFetch is set when the node takes a lock key of the file: its next O_APPEND WRITE reads
	// the attributes first.
	appendFetch bool
	// others is the committed size as another node last left it, told the last size a reply gave the
	// kernel, shift how far past the kernel's offset the node's last O_APPEND call under a lock went, whose
	// last WRITE ended at the offset next.
	others, told, shift, next uint64
	// failed is set by a direct WRITE that failed (undoesWrite), until its undoing, or a truncate that may be it fails (mayUndo).
	failed bool
	// refetch is set when the session lease runs again while the file is open, or the node takes a
	// lock key of it, until a fetch sent since takes its attributes: its next READ fetches them first.
	refetch bool
}

type handle struct {
	ino     uint64
	session uint64
	// file is a file's handle, not a directory's; lost the errno of writes acknowledged and then
	// lost, as by a failed flush or a predecessor that gave the kernel the handle while its file
	// had writes no commit carried, which its next FLUSH or FSYNC fails with. open is the unique
	// of the request that handed it out (Handle.Open), failed that of the request that took its
	// errno (Handle.Failed); unheld once the machine releases it (Handle.Unheld); adopted from a
	// predecessor, released if it was Unheld there, its release in the predecessor's trace.
	file, unheld, adopted, released bool
	// direct is set when its open answered direct I/O (Handle.Direct), readOnly when it was opened
	// O_RDONLY by this daemon: which mode a predecessor's had its state does not say.
	direct   bool
	readOnly bool
	// odirect is set while the kernel's open flags of it hold O_DIRECT, as its open or last WRITE said.
	odirect bool
	// counted is set once its release counted its lost.
	counted bool
	lost    fuseproto.Errno
	// gone is set once the file was cut to no bytes since lost was, so that taking it leaves nothing to owe.
	gone bool
	// owes is the errno of a loss only an FSYNC through it fails with: one of before its open, or one
	// a FLUSH of it reported (reported).
	owes         fuseproto.Errno
	open, failed uint64
	// drops is the node's reported when its open had the kernel drop the file's pages while owed.
	drops int64
	// count is the entries a directory handle returned, the last of its own names last, empty
	// while it returned only "." and "..".
	count uint64
	last  []byte
}

// transfer notes READ or WRITE r of n, received at now. A WRITE over bytes a READ received since
// a reply that may have dropped the kernel's pages of n asked for shows the kernel a new mtime:
// that drop may have taken a page the WRITE's write() filled before it sent the WRITE, and the
// READ put the old bytes back as current, which auto_inval_data drops at the attributes the
// kernel fetches after the write. The write() holds the inode lock from its fill to its WRITE,
// so a write-through WRITE (no FUSE_WRITE_CACHE) ends the READs that could precede one, and none
// in that window comes from the writing thread: a WRITE skips READs its own thread sent (in.h.pid),
// which PID 0, a thread outside the mount's PID namespace, never names. A WRITE through a direct
// handle shows a new mtime too: it went past the page cache, whose pages of its range a kernel
// before 6.6 keeps (fuse_direct_io), and the write marks the attributes stale, so the next cached
// read fetches them and drops the pages.
func (n *node) transfer(r *fuseproto.Request, now int64, direct bool) {
	lo := r.Offset
	switch {
	case r.Opcode == fuseproto.OpRead && n.dropped:
		n.reads.add(lo, lo+uint64(r.Size), r.PID)
	case r.Opcode == fuseproto.OpWrite:
		hi := lo + uint64(len(r.Data))
		n.size = max(n.size, hi)
		if direct || n.reads.overlaps(lo, hi, r.PID) {
			n.reported = meta.Mtime(max(n.attr.Mtime, n.reported), now, 0)
			n.hidden, n.owed = false, false
		}
		if r.OpFlags&fuseproto.WriteCache == 0 {
			n.reads.n = 0
		}
	}
}

// bring stores in n attributes a, as a read brought them or a Txn of the node's own left them. from is
// what they started from: a itself for a read, what the Txn read for itself, or n's own, &n.attr. When
// n holds others another node changed the file, and may have cut it with the purge still to come: the
// drain of that cut finds n holding its size already, so it is marked here (lowered).
func (m *Machine) bring(n *node, from, a *meta.Attr) {
	if n.attr != *from && (from == a || !m.plant.cutUnmarked) {
		n.lowered = m.seq
	}
	if n.attr != *from {
		n.others = from.Size
	}
	n.attr = *a
}

// passed notes the answer of n's own Txn, which left attributes a, and reports whether n took later
// ones while it was on its way.
func (m *Machine) passed(n *node, a *meta.Attr) bool {
	m.change(n)
	n.taken = m.seq
	return newer(&n.attr, a) && !m.plant.lateTxnTaken
}

// stored takes a, which n's own Txn stored. Another node's commit that Txn landed on shows only in
// a's mtime, so when the kernel was shown one as late while the Txn was in flight, by a WRITE or a
// fetch, the next shown is 1 ns past that.
func (m *Machine) stored(n *node, a *meta.Attr) {
	if !m.passed(n, a) {
		m.bring(n, &n.attr, a)
	}
	if n.reported != 0 && n.reported >= a.Mtime {
		n.reported++
	} else {
		n.reported, n.hidden, n.owed = 0, false, false
	}
}

// take has n hold a, which started from from (bring), noting a write of another node's that the
// kernel would not see in them: one after which the mtime is no later than one it was shown, which
// it may hold. The mtime n held before does not tell, as a fetch for a getxattr or a commit shows the
// kernel none; one that did not move hides a write only if a call set it back (meta.Attr.SetBacks), so
// a chmod, chown, link, rename or setxattr, which moves the ctime alone, costs nothing.
// The first a successor takes of a file with writes to show (adopt, transfer) moves its mtime at now
// past the stored one: the kernel may hold that one, or any its predecessors showed past it. The mode
// says that it is the first, as a stored one is never 0, where a file's mtime may be.
func (m *Machine) take(n *node, from, a *meta.Attr, now int64) {
	old := n.attr
	m.bring(n, from, a)
	switch {
	case old.Mode == 0 && n.reported != 0:
		n.reported = max(n.reported, now, a.Mtime+1+now%1e6)
	case old.Mode&meta.ModeType != meta.ModeFile:
	case a.Mtime == old.Mtime && (a.SetBacks == old.SetBacks || m.plant.setBackUnseen):
	case max(n.top, n.reported) >= a.Mtime:
		n.unseen()
	default:
		n.owed = false
	}
}

// unseen notes a change of n that its stored mtime may not show the kernel, as another node's write
// followed by a utimes back to the old time: n's reads are shown an mtime no kernel of the node was
// shown, whose answer drops the pages. A stat is still given the stored one, unless it was shown one
// past it already. The kernel may discard an answer, so reads are shown it until a request comes
// through a handle whose open dropped the pages since (reached).
func (n *node) unseen() {
	if n.attr.Mode&meta.ModeType != meta.ModeFile {
		return
	}
	n.hidden = n.hidden || n.reported == 0 || n.reported <= n.attr.Mtime
	n.reported = max(n.attr.Mtime, n.reported) + 1
	if n.reported == n.mtime {
		n.reported++
	}
	n.owed = n.hidden
}

// readersFlush reports the kernel's FLUSH of a handle opened read-only. A WRITE's handle does not tell who
// wrote: the kernel writes a mapping's pages back through any of the file's writable handles.
func (m *Machine) readersFlush(r *fuseproto.Request) bool {
	h := m.handles[r.Fh]
	return r.Opcode == fuseproto.OpFlush && r.Unique != 0 && h != nil && h.readOnly
}

// reached notes a request through h, which the kernel sends once h's open is done with the pages.
func (n *node) reached(h *handle) {
	n.owed = n.owed && (h == nil || h.drops != n.reported)
}

// revalidated sets the mtime a, n's attributes shown to a read or lseek through h, is to have.
func (n *node) revalidated(h *handle, a *meta.Attr) {
	n.reached(h)
	if n.owed {
		a.Mtime = n.reported
		a.Ctime = max(a.Ctime, a.Mtime)
	}
}

// span is up to four disjoint byte ranges, sorted, each with the thread that read it, 0 once
// joined with another's; a fifth joins the two closest.
type span struct {
	n int
	r [5][3]uint64
}

func (s *span) add(lo, hi uint64, pid uint32) {
	s.r[s.n] = [3]uint64{lo, hi, uint64(pid)}
	s.n++
	for i := s.n - 1; i > 0 && s.r[i][0] < s.r[i-1][0]; i-- {
		s.r[i], s.r[i-1] = s.r[i-1], s.r[i]
	}
	k := 0
	for i := 1; i < s.n; i++ {
		if s.r[i][0] <= s.r[k][1] {
			s.r[k][1] = max(s.r[k][1], s.r[i][1])
			s.r[k][2] = joined(s.r[k][2], s.r[i][2])
		} else {
			k++
			s.r[k] = s.r[i]
		}
	}
	s.n = k + 1
	if s.n == 5 {
		j := 0
		for i := 1; i < 4; i++ {
			if s.r[i+1][0]-s.r[i][1] < s.r[j+1][0]-s.r[j][1] {
				j = i
			}
		}
		s.r[j][1], s.r[j][2] = s.r[j+1][1], joined(s.r[j][2], s.r[j+1][2])
		copy(s.r[j+1:], s.r[j+2:])
		s.n = 4
	}
}

func joined(a, b uint64) uint64 {
	if a != b {
		return 0
	}
	return a
}

// overlaps reports a range in lo to hi read by another thread than pid, or by any while pid is 0.
func (s *span) overlaps(lo, hi uint64, pid uint32) bool {
	for _, r := range s.r[:s.n] {
		if lo < r[1] && r[0] < hi && (pid == 0 || r[2] != uint64(pid)) {
			return true
		}
	}
	return false
}

// dropping notes that a reply gives the kernel attributes a of n, which drop its pages of n when
// it holds the inode, past held lookups, at another size or mtime (fuse_change_attributes).
func dropping(n *node, a *meta.Attr, held uint64) {
	n.dropped = n.dropped || n.lookups > held && (a.Size != n.size || a.Mtime != n.mtime)
	n.size, n.told, n.mtime, n.top = a.Size, a.Size, a.Mtime, max(n.top, a.Mtime)
}

func (m *Machine) node(ino uint64) *node {
	n := m.nodes[ino]
	if n == nil {
		n = &node{}
		m.nodes[ino] = n
	}
	return n
}

// handle opens a handle of ino, a file's or a directory's, and returns its number.
func (m *Machine) handle(ino uint64, file bool) uint64 {
	var h *handle
	if k := len(m.freeFh); k > 0 {
		h, m.freeFh = m.freeFh[k-1], m.freeFh[:k-1]
		*h = handle{last: h.last[:0]}
	} else {
		h = &handle{}
	}
	h.ino, h.session, h.file = ino, m.cfg.Session, file
	m.nextFh++
	m.handles[m.nextFh] = h
	if file {
		m.files, m.changed = append(m.files, m.nextFh), true
	}
	return m.nextFh
}

// lock makes o the one request changing its inode's attributes; false queues it behind the holder.
func (m *Machine) lock(o *op, n *node) bool {
	if n.busy == nil || n.busy == o {
		n.busy = o
		return true
	}
	n.queue = append(n.queue, o)
	return false
}

// lockOpen locks n for an open or CREATE that registers, as lock does.
func (m *Machine) lockOpen(o *op, n *node) bool {
	if m.plant.openUnheld && (n.busy == nil || n.busy.req.Opcode != fuseproto.OpRelease) {
		return true
	}
	return m.lock(o, n)
}

// unlock hands o's locks on until a queued request takes each: its inode's, and a CREATE's of
// the file it opens. One may end without them, as a commit finding nothing left to commit does.
func (m *Machine) unlock(o *op, out *Output) {
	if locking(o) {
		m.lockEnded(o, out)
	}
	m.unhold(o, o.req.NodeID, out)
	if o.req.Opcode == fuseproto.OpCreate {
		m.unhold(o, o.child, out)
	}
}

func (m *Machine) unhold(o *op, ino uint64, out *Output) {
	n := m.nodes[ino]
	if n == nil || n.busy != o {
		return
	}
	n.busy = nil
	for n.busy == nil && len(n.queue) > 0 {
		p := n.queue[0]
		n.queue = n.queue[:copy(n.queue, n.queue[1:])]
		m.run(p, out)
	}
}

func (m *Machine) forget(ino, n uint64) {
	nd := m.nodes[ino]
	if nd == nil || ino == meta.RootInode {
		return
	}
	nd.lookups -= min(n, nd.lookups)
	m.drop(ino, nd)
}

// change notes that the machine changed n's attributes, so a fetch read before is fetched again.
func (m *Machine) change(n *node) {
	m.seq++
	n.changed = m.seq
}

func (m *Machine) drop(ino uint64, n *node) {
	if n.lookups == 0 && m.opens(n) == 0 && n.busy == nil && !n.wrote && ino != meta.RootInode {
		delete(m.nodes, ino)
	}
}

// made reports whether o's last send was a create's Txn, whose replay record ends with the inode
// it made.
func made(o *op) bool {
	switch o.req.Opcode {
	case fuseproto.OpCreate, fuseproto.OpMkdir, fuseproto.OpSymlink, fuseproto.OpMknod:
		return o.step == 3 && !o.trunc
	}
	return false
}

// foreign reports whether o's Txn was answered from the replay record of one that a process before
// this one sent.
func (o *op) foreign() bool { return o.replayed && o.req.Unique&fuseproto.UniqueResend != 0 }

// readLeft reads the attributes of ino, which a Txn answered from its replay record changed, before o's last
// step holds or answers them: that Txn was built from another process's clock, reads and writes, so what
// o built for it no Txn may have stored, and another node may have changed the file since.
func (m *Machine) readLeft(o *op, ino uint64, out *Output) {
	o.left, o.step, o.got = ino, stepReread, [len(o.got)]got{}
	m.fetch(o, ino, false, out)
	if cuts(o) {
		m.purge(o, ino, false, out)
	}
}

// cuts reports whether o is a call that may cut a file.
func cuts(o *op) bool {
	return o.req.Opcode == fuseproto.OpSetattr && o.req.Setattr.Valid&fuseproto.AttrSize != 0 ||
		o.req.Opcode == fuseproto.OpCreate && o.req.Flags&oTrunc != 0
}

// tookLeft takes what readLeft read, and reports whether o goes on to its last step. The kernel walks the path
// of an open with O_TRUNC again on ESTALE, and makes the file anew. Where the purge of a cut is still to come, it
// ends the claims that purge's drain would end (drain), as o returns before that drain and its process may
// look at once; with no purge left, the drain has ended them. o holds the file since before its Txn, so no
// drain of it runs in between. A deletion's purge ends none: the file is gone, and o fails.
func (m *Machine) tookLeft(o *op, out *Output) bool {
	if m.older(o, o.left) {
		m.readLeft(o, o.left, out)
		return false
	}
	n, ok := m.took(o, o.left)
	if !ok {
		errno := ENOENT
		if o.req.Opcode == fuseproto.OpCreate && o.req.Flags&(oTrunc|oExcl) == oTrunc {
			errno = ESTALE
		}
		m.fail(o, errno, out)
		return false
	}
	// A write of the node's since the cut counts from a later ctime: one sent once a poll found the entry gone, which
	// was still there at this read, holds bytes past the size that nothing cut.
	if n.written != 0 && n.wctime < n.attr.Ctime && !m.plant.replayShowsCut {
		cut, wait := m.leftByCut(o, o.left, out)
		if wait {
			return false
		}
		if cut {
			lower(n, o.left, 0, out)
		}
	}
	o.step = -1
	return true
}

// byAnother reads what o's Txn left (readLeft), and reports whether o's last step waits for it. That of a call
// not named here gets no attributes, so it can hold none that its Txn did not store.
func (m *Machine) byAnother(o *op, out *Output) bool {
	switch o.req.Opcode {
	case fuseproto.OpFlush, fuseproto.OpFsync:
		return false
	case fuseproto.OpCreate:
		if m.plant.replayCuts {
			return false
		}
		// An O_TRUNC's cut (TxnDone took a create's own record before), the predecessor's or one of this
		// daemon's own whose answer was lost: tookLeft ends the claim of the writes made before it alone.
		m.unanswered(o, trace.FileUnanswered)
		o.trunc = false
		m.readLeft(o, o.child, out)
		return true
	case fuseproto.OpSetattr, fuseproto.OpFallocate:
		if o.carry {
			return false
		}
		m.answered(o, timesOrSize(&o.req.Setattr), o.attr.Size)
	case fuseproto.OpWrite:
		m.unanswered(o, trace.FileUnanswered)
	case fuseproto.OpLink:
		m.readLeft(o, o.req.OldNodeID, out)
		return true
	default:
		o.attr = meta.Attr{}
		return false
	}
	m.readLeft(o, o.req.NodeID, out)
	return true
}

// entryKey reports a directory entry's key, which a case index's folded key is not.
func entryKey(key []byte) bool {
	var k meta.Key
	return meta.DecodeKey(key, &k) == nil && k.Tag == meta.InodeEntry
}
