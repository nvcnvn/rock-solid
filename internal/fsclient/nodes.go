package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// claim is how far a node's writes reach past every size it knows the servers stored since it counted them: written is the end
// of them all, acked of those answered, as a WRITE that syncs counts from when its bytes landed, before its answer. wctime is the ctime
// of the attributes the node sent the write that written is the end of under: a drain cuts one sent before its truncate.
type claim struct {
	written, acked uint64
	wctime         int64
}

func (c *claim) add(end uint64, ctime int64, answered bool) {
	if end >= c.written {
		c.written, c.wctime = end, ctime
	}
	if answered {
		c.acked = max(c.acked, end)
	}
}

// past is what c leaves to claim once the servers stored size.
func (c claim) past(size uint64) claim {
	if c.acked <= size {
		c.acked = 0
	}
	if c.written <= size {
		return claim{}
	}
	return c
}

// carries notes what n is to claim once the Txn just built, which stores size, lands. Every write counted until then adds to it.
func (n *node) carries(size uint64) { n.since = n.claim.past(size) }

// cutTo cuts what n claims to at most size.
func (n *node) cutTo(size uint64) {
	for _, c := range [...]*claim{&n.claim, &n.since} {
		c.written, c.acked = min(c.written, size), min(c.acked, size)
	}
}

// node is what the machine knows of an inode.
type node struct {
	// attr is what the owner stored, its size and ctime by one Txn: a drain keeps a write sent under a truncate's
	// ctime or a later one, so a ctime made here, or an older size beside a newer ctime, hides the cut from it.
	attr meta.Attr
	// parent is a directory's, read with its attributes.
	parent uint64
	// last is the sequence of the last request read for the inode, changed that of the machine's
	// last change of its attributes, and given the last sequence read when the machine gave the
	// kernel its attributes with a timeout, or before it made this node, not knowing what it gave till then.
	last    uint64
	changed uint64
	given   uint64
	lookups uint64
	// opens is its handles opened under session sess.
	opens int
	sess  uint64
	// attrLost is the unique, without UniqueResend, of the last revalidation of the file a resume
	// dropped while it was in hand (Mount.Resumed); 0 if none.
	attrLost uint64
	// opened is the attributes its last open saw and openedAs its reported then, which say whether the kernel's pages are
	// current. opening is the sequence of the first open that saw these, and emptied says that the kernel is known to have
	// dropped the pages for one that did.
	opened   meta.Attr
	openedAs int64
	opening  uint64
	emptied  bool
	// claim is what the node claims of the size, and since what it will claim once the Txn under way that stores a size
	// lands (carries, sizeStored). wrote and lastWrite say whether a write is yet to have its mtime committed and the wall-clock
	// time the last was sent. writes counts every write acknowledged, which a commit compares: one sent before the last can be
	// acknowledged after it.
	claim
	since claim
	wrote bool
	// heard says that every such write is one a predecessor gave as lost (Handle.Lost), of which the handles hear already.
	heard     bool
	lastWrite int64
	writes    uint64
	// syncs is set while the file is among the machine's unsyncedFiles, and lost once a flush lost writes, until one is
	// acknowledged: their time is not stored unasked, as though they were kept. The next fsync or close, which tells of
	// the loss, stores it.
	syncs, lost bool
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
	// seen is the stored attributes whose changes the kernel's pages all have: those of its last answer with the stored mtime,
	// given at seenAt, or what commits of the node's own that no other node's came before made of them (keeps).
	seen   meta.Attr
	seenAt core.Tick
	// lossy is set once a handle of it took a loss, until an open finds none untold.
	lossy    bool
	size     uint64
	mtime    int64
	top      int64
	reported int64
	hidden   bool
	owed     bool
	// hides counts the changes that raised reported, as an mtime set back brings a value of it round again.
	hides uint64
	// unknown is set at an adoption until a reply shows the kernel an mtime: it holds one a predecessor
	// showed it, perhaps past the stored one, which another node's commit or the node's own may store next.
	unknown bool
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
	sent   [flights]wbuf
	// landed is the end of the file's uncommitted writes that are on the chunks, kept while a buffer holds others, and short says that
	// a flush failed with no handle left to hear of it, so that the size the next commit sets is cut to landed.
	landed uint64
	short  bool
	// entry is the file's in the kept area, whose Ino is set by the first write counted, and unkept says that
	// the index had no place for it.
	entry  Entry
	unkept bool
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
	// odirect is set while the kernel's open flags of it hold O_DIRECT, as its open or last WRITE but a mapped page's said.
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
	// drops is the node's hides when its open had the kernel drop the file's pages while owed.
	drops uint64
	// empties is the node's opening when its open had the kernel drop the file's pages, until a request came through it.
	empties uint64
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

// kept is the mtime past the stored one that n's next commit or truncate goes past, as the kernel may hold it. One still
// to be shown in place of a predecessor's is itself past the one that commit stores.
func (n *node) kept() int64 {
	if n.unknown {
		return 0
	}
	return n.reported
}

// bring stores in n attributes a, as a read brought them or a Txn of the node's own left them. from is
// what they started from: a itself for a read, what the Txn read for itself, or n's own, &n.attr. When
// n holds others another node changed the file, and may have cut it with the purge still to come: the
// drain of that cut finds n holding its size already, so it is marked here (lowered).
// While the kernel's mtime of n is unknown, the one to show it goes past each a stores: by 2 ns to about
// 1 ms, never the 1 ns that a daemon or a commit moves one by, and another shift for each incarnation.
func (m *Machine) bring(n *node, from, a *meta.Attr) {
	if n.attr != *from && (from == a || !m.plant.cutUnmarked) {
		n.lowered = m.seq
	}
	if n.attr != *from {
		n.others = from.Size
	}
	n.attr = *a
	if n.unknown {
		n.reported = max(n.reported, a.Mtime+2+int64(core.NewRand(m.inc).Below(1<<20)))
		n.hidden, n.owed = false, false
	}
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
// fetch, the next shown is 1 ns past that. One that n took later attributes than a ends nothing: what
// the kernel is still to be shown is of a change since.
func (m *Machine) stored(n *node, a *meta.Attr) {
	passed := m.passed(n, a)
	if !passed {
		m.bring(n, &n.attr, a)
	}
	if n.reported != 0 && n.reported >= a.Mtime {
		n.reported++
	} else if !passed {
		n.reported, n.hidden, n.owed = 0, false, false
	}
}

// take has n hold a, which started from from (bring), noting a write of another node's that the
// kernel would not see in them: one after which the mtime is no later than one it was shown, which
// it may hold. The mtime n held before does not tell, as a fetch for a getxattr or a commit shows the
// kernel none; one that did not move hides a write only if a call set it back (meta.Attr.SetBacks), so
// a chmod, chown, link, rename or setxattr, which moves the ctime alone, costs nothing.
// The clock's time is past any its predecessor showed for writes no commit carried, which bring does not know to pass.
func (m *Machine) take(n *node, from, a *meta.Attr, now int64) {
	old, was := n.attr, n.reported
	m.bring(n, from, a)
	switch {
	case n.unknown:
		if n.wrote {
			n.reported = max(n.reported, now)
		}
		n.unknown = !m.plant.readTakenAsShown
	case old.Mode&meta.ModeType != meta.ModeFile:
	case a.Mtime == old.Mtime && (a.SetBacks == old.SetBacks || m.plant.setBackUnseen):
	case max(n.top, n.reported) >= a.Mtime:
		n.unseen()
		if m.plant.lastShownOnly {
			if n.reported = max(a.Mtime, was) + 1; n.reported == n.mtime {
				n.reported++
			}
		}
	default:
		n.owed = false
	}
}

// unseen notes a change of n that its stored mtime may not show the kernel, as another node's write
// followed by a utimes back to the old time: n's reads are shown an mtime no kernel of the node was
// shown, whose answer drops the pages. A stat is still given the stored one, unless it was shown one
// past it already. The kernel may discard an answer, so reads are shown it until a request comes
// through a handle whose open dropped the pages since (reached), and that mtime is past every one it
// was shown, as it holds the one before a discarded answer's.
func (n *node) unseen() {
	if n.attr.Mode&meta.ModeType != meta.ModeFile {
		return
	}
	n.hidden = n.hidden || n.reported == 0 || n.reported <= n.attr.Mtime
	n.reported = max(n.attr.Mtime, n.reported, n.top) + 1
	n.owed = n.hidden
	n.hides++
}

// readersFlush reports the kernel's FLUSH of a handle opened read-only. A WRITE's handle does not tell who
// wrote: the kernel writes a mapping's pages back through any of the file's writable handles.
func (m *Machine) readersFlush(r *fuseproto.Request) bool {
	h := m.handles[r.Fh]
	return r.Opcode == fuseproto.OpFlush && r.Unique != 0 && h != nil && h.readOnly
}

// returned notes a request through h, no mapped page's nor a RELEASE. The kernel drops the pages for an open without keep_cache
// before open returns (fuse_open, fs/fuse/file.c), so a request the opener makes through the handle says that it did. A RELEASE
// does not: the kernel opens and releases a handle of its own for lsattr and file_getattr(2) (fs/fuse/ioctl.c) and drops no page,
// where a close(2) sends a FLUSH first. A mapped page's WRITE goes through a writable handle the kernel picks.
func (n *node) returned(h *handle) {
	if h.empties != 0 {
		n.emptied, h.empties = n.emptied || h.empties == n.opening, 0
	}
}

// reached notes a request through h, which the kernel sends once h's open is done with the pages.
func (n *node) reached(h *handle) {
	n.owed = n.owed && (h == nil || h.drops != n.hides)
}

// revalidated sets the mtime a, n's attributes shown to a read or lseek through h, is to have.
func (n *node) revalidated(h *handle, a *meta.Attr) {
	n.reached(h)
	if n.owed {
		a.Mtime = n.reported
		a.Ctime = max(a.Ctime, a.Mtime)
	}
}

// keepsFor is how long a read is given the mtime the kernel holds in place of the stored one.
const keepsFor core.Tick = 1_000_000

// keeps is the whole rule by which a read's answer keeps the mtime the kernel holds: only if the attributes stored are the
// very ones its pages are known to match (seen), the kernel is owed no other mtime (reported), and it was given the stored
// one less than a second ago. All else gives the read the stored mtime, which drops the pages. Each drop spared matters: a
// page dropped between a write()'s fill and its WRITE is read back old, for as long as the kernel discards the answers with
// a newer mtime (issue #664).
func (m *Machine) keeps(n *node) bool {
	return n.seen == n.attr && (n.reported == 0 || m.plant.owedIsSeen) && m.tick-n.seenAt < keepsFor
}

// statted sets the mtime a, n's attributes shown to a stat while a process of the node holds a lock of the
// file, is to have while its reads are owed one: a mapping its caller makes next asks for no attributes of
// its own (fuse_file_mmap), so the stat's answer is what drops the old pages. It is the one reads are shown, so
// that a stat and a read in turn keep the pages, or, where the kernel was shown a far later one, within about
// a millisecond of the stored one: by another shift for each change and incarnation, drawn, as the stored one can
// go back by what a counted shift went on.
func (m *Machine) statted(n *node, a *meta.Attr) {
	if a.Mtime = n.reported; n.reported-n.attr.Mtime > 1<<20 {
		a.Mtime = n.attr.Mtime + 2 + int64(core.NewRand(m.inc<<32^n.hides).Below(1<<20))
	}
	a.Ctime = max(a.Ctime, a.Mtime)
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
func (m *Machine) dropping(n *node, a *meta.Attr, held uint64) {
	n.dropped = n.dropped || n.lookups > held && (a.Size != n.size || a.Mtime != n.mtime)
	n.size, n.told, n.mtime, n.top, n.unknown = a.Size, a.Size, a.Mtime, max(n.top, a.Mtime), false
	if a.Mtime == n.attr.Mtime {
		n.seen, n.seenAt = n.attr, m.tick
	}
}

func (m *Machine) node(ino uint64) *node {
	n := m.nodes[ino]
	if n == nil {
		n = &node{given: max(m.seq, 1) - 1}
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
		m.leaveMade(o, out)
	}
}

// leaveMade has CREATE o let go of the file it opens, or meant to make, whose node goes if the machine learned nothing of it.
func (m *Machine) leaveMade(o *op, out *Output) {
	n := m.nodes[o.child]
	if n == nil || n.busy != o {
		return
	}
	m.unhold(o, o.child, out)
	if n.attr == (meta.Attr{}) {
		m.drop(o.child, n)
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
		m.seq++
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

// foreign reports whether the replay record that answered o's Txn may hold another one: one that a process before this one sent, or, of
// a call that changes the size or commits, one o sent before it built this from later attributes, a copy of which landed late. An O_TRUNC's
// has none: it keeps the file while it is built again, so the purge that refused the first ends after it.
func (o *op) foreign() bool {
	if !o.replayed || o.req.Unique&fuseproto.UniqueResend != 0 {
		return o.replayed
	}
	switch o.req.Opcode {
	case fuseproto.OpSetattr, fuseproto.OpFallocate, fuseproto.OpWrite, fuseproto.OpFlush, fuseproto.OpFsync:
		return o.earlier
	}
	return false
}

// stamps reports a call that may be answered by the record of a Txn it built before its last, and so stamps each that it builds beside a copy
// of one: only of the last does the node know which of its writes the size covers, so only then does its claim on them end (carries).
func (o *op) stamps() bool {
	switch o.req.Opcode {
	case fuseproto.OpSetattr, fuseproto.OpFallocate, fuseproto.OpWrite, fuseproto.OpFlush, fuseproto.OpFsync:
		return o.attr.Mode&meta.ModeType != meta.ModeDir
	}
	return false
}

// readLeft reads the attributes of ino, which a Txn answered from its replay record changed, before o's last
// step holds or answers them: that Txn was built from other reads and writes, so what o built last no Txn may
// have stored, and another node may have changed the file since.
func (m *Machine) readLeft(o *op, ino uint64, out *Output) {
	o.left, o.step, o.got = ino, stepReread, [len(o.got)]got{}
	m.fetch(o, ino, false, out)
	if cuts(o) {
		m.purge(o, ino, false, out)
		o.cleared = m.node(ino).cleared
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
	// The copy that landed may be from before a write the last build covers or cuts, so the node claims all it wrote past the size read. A
	// drain ends the claim on what a truncate cut. A LINK does not hold the file, so since is that of the call that does.
	if n.busy == o {
		n.carries(o.attr.Size)
	}
	// A write of the node's since the cut counts from its ctime or a later one. The entry may be gone since o read it: once another
	// read of the node's found none, a write past the size may be sent, and a ctime another node moved on since would hide that
	// nothing cut it, so o reads both again.
	if n.written != 0 && n.wctime < n.attr.Ctime && !m.plant.replayShowsCut {
		cut, wait := m.leftByCut(o, o.left, out)
		if wait {
			return false
		}
		if cut && n.cleared != o.cleared && !m.plant.replayReadsOnce {
			m.readLeft(o, o.left, out)
			return false
		}
		if cut {
			lower(n, o.left, 0, out)
			m.keep(n)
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
