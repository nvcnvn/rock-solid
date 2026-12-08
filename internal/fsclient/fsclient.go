// Package fsclient is the daemon's sans-IO half of one FUSE mount: the Machine, decoded requests in
// and MetaStore reads and Txns, chunk-client calls and FUSE replies out, and the Mount that makes
// those calls through a meta.Client and a chunk client, request frames in and actions and reply
// frames out.
package fsclient

import (
	"encoding/binary"
	"errors"
	"slices"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The errnos the machine answers with.
const (
	EPERM        fuseproto.Errno = 1
	ENOENT       fuseproto.Errno = 2
	EIO          fuseproto.Errno = 5
	ENXIO        fuseproto.Errno = 6
	E2BIG        fuseproto.Errno = 7
	EACCES       fuseproto.Errno = 13
	EEXIST       fuseproto.Errno = 17
	ENOTDIR      fuseproto.Errno = 20
	EISDIR       fuseproto.Errno = 21
	EINVAL       fuseproto.Errno = 22
	EFBIG        fuseproto.Errno = 27
	ENOSPC       fuseproto.Errno = 28
	ERANGE       fuseproto.Errno = 34
	ENAMETOOLONG fuseproto.Errno = 36
	ENOTEMPTY    fuseproto.Errno = 39
	ENODATA      fuseproto.Errno = 61
	EPROTO       fuseproto.Errno = 71
	EOPNOTSUPP   fuseproto.Errno = 95
)

// oExcl and oTrunc are open(2)'s O_EXCL and O_TRUNC.
const (
	oExcl  = 0o200
	oTrunc = 0o1000
)

// NameMax is the longest name a directory entry takes.
const NameMax = 255

// maxRaise is the most chunks one raise of alloc_end adds.
const maxRaise = 16

// Config is a mount's volume and session.
type Config struct {
	Volume    uint32
	Pool      core.PoolID
	CaseIndex bool
	Session   uint64
	Mount     uint32
	// SlotLimit is where the volume's shard's slots end.
	SlotLimit uint32
	// Strict sets every timeout handed the kernel to 0.
	Strict bool
	// Grants are the node's space grants, which WRITEs are buffered under, up to WriteBack bytes of
	// the loop's pool; with none every WRITE goes through.
	Grants    *meta.GrantClient
	WriteBack int
	// Size is the volume's size in bytes, which WRITEs may not extend its files past; 0 for none.
	Size uint64
}

// Read asks for the keys of [Start, End), at most Limit, from the shard leader's lease reads; Reg
// makes it an open or a release of the file by Session's Mount at the file's owner, or the answer
// to the drain of the file by the owner of Term.
type Read struct {
	Token      uint64
	Start, End []byte
	Limit      int
	Reg        byte
	Session    uint64
	Mount      uint32
	Term       uint64
	// Poll holds the Read for PurgePoll, or After if longer, before it is sent.
	Poll  bool
	After core.Tick
}

// TxnSend is a Txn to send, which stays unchanged until TxnDone settles Token.
type TxnSend struct {
	Token uint64
	Txn   *meta.Txn
}

// ChunkCall is a chunk-client call: Read N bytes at Off of File, zero Punch bytes there, or write
// Data there, which aliases the request's frame or the machine's memory until the call is made.
type ChunkCall struct {
	Token uint64
	Read  bool
	File  chunkstore.File
	Off   uint64
	N     uint32
	Data  []byte
	Punch uint64
	// Granted marks a flush of buffered bytes, under the node's space grant.
	Granted bool
}

// Opener asks for the credentials of process PID beyond its request's, for a CREATE that opens a
// file already there; OpenerDone settles Token.
type Opener struct {
	Token uint64
	PID   uint32
}

// Creds is a process's credentials beyond a request's: its supplementary groups, and Override when
// it holds CAP_DAC_OVERRIDE.
type Creds struct {
	Groups   []uint32
	Override bool
}

// Output is what one call into the machine emits; the driver makes its calls in order.
type Output struct {
	// Replies holds FUSE reply frames back to back, each starting with its length, and Data the
	// replies carrying a READ's data, each a frame at the start of a pool buffer the driver writes
	// and frees.
	Replies []byte
	Data    []core.IOBuf
	Reads   []Read
	Txns    []TxnSend
	Chunks  []ChunkCall
	Openers []Opener
}

// Reset empties the output for reuse.
func (o *Output) Reset() {
	o.Replies, o.Data, o.Reads, o.Txns, o.Chunks, o.Openers = o.Replies[:0], o.Data[:0], o.Reads[:0], o.Txns[:0], o.Chunks[:0], o.Openers[:0]
}

// plants are bugs a test plants.
type plants struct {
	// raiseAfterWrite raises alloc_end after the chunk write past it rather than before.
	raiseAfterWrite bool
	// noIDBase starts a fenced session's chunk client numbering at 0, noAbandon leaves the old
	// client's parts in flight, dropRefused completes no chunk of a call the client refused, and
	// retryLasting sends again a Read answered with an error that lasts.
	noIDBase, noAbandon, dropRefused, retryLasting bool
	// entryCached gives a regular file's entry the attribute timeout, and attrPastLease gives every
	// timeout in full though the session lease ends sooner.
	entryCached, attrPastLease bool
	// staleKept drops the whole stale check: attributes fetched before the machine's own change,
	// or before a later request for the inode, are written as fetched.
	staleKept bool
	// readPastWrite sends a READ without waiting for the WRITEs of its bytes sent before it,
	// resentUnsorted serves the requests the kernel resent in the order it resent them, and
	// lastingMissing takes a Read answered with an error that lasts as finding no key.
	readPastWrite, resentUnsorted, lastingMissing bool
	// noRegister registers no open at the owner, openUnheld holds an open's or CREATE's inode only
	// behind a release in flight, not until its registration is answered, fencedServed serves a
	// handle of a session the mount has left, and handOutStale hands out a handle for an open
	// registered under a session the mount has since left.
	noRegister, openUnheld, fencedServed, handOutStale bool
	// noReclaim re-registers none of the mount's open files when a new owner asks, and handOutFirst
	// marks no open in flight then, so the old owner's answer hands out its handle.
	noReclaim, handOutFirst bool
	// keepOnResume drops none of the kernel's pages on a resume, and txnLapsed and writeLapsed send
	// a Txn and a chunk write while the lease has lapsed; txnLapsed brings back the timing at which
	// two seeds of the truncate run found other bugs.
	keepOnResume, txnLapsed, writeLapsed bool
	// noCut keeps the bytes a node wrote past a truncate's size when its drain takes the size
	// (neg-no-cut), extendOverPurge extends a file without waiting for its purge
	// (neg-extend-over-purge), and daemonPunch and tailInMemory have the truncating node zero the
	// rest of the new size's chunk (neg-daemon-punch), or of its block (neg-tail-in-memory, with
	// the purger's first punch from the next block), by a write at its next commit.
	noCut, extendOverPurge, daemonPunch, tailInMemory bool
	// noDrain is the shard's: its purger frees a range before the openers' drains (neg-no-drain).
	noDrain bool
	// noIncFence serves a resumed session before its incarnation is acknowledged
	// (neg-no-incarnation-fence).
	noIncFence bool
	// stateAfterReplies writes the mount's state after the replies of a pass rather than before.
	stateAfterReplies bool
	// failedOpenKept keeps the handle a resent OPEN or CREATE that fails handed out at its first send.
	failedOpenKept bool
	// lossToOwnOnly sets a failed flush's EIO on the flushing request's handle alone, lossToAll on
	// every handle of the mount, lossKept reports it at every FLUSH and FSYNC rather than once, and
	// flushDropped fails a flush the chunk client refused for want of pool rather than sending it
	// again.
	lossToOwnOnly, lossToAll, lossKept, flushDropped bool
	// lockUnacked frees a fenced session's lock keys before its fence is acknowledged, lockLocal
	// grants over a conflicting owner of the mount, locksDropped adopts no predecessor's lock, and
	// lockNoWriter writes lock keys that name no daemon, and leftForgotten keeps no lock of a
	// session the mount left.
	lockUnacked, lockLocal, locksDropped, lockNoWriter, leftForgotten bool
}

// Machine serves one mount. Each request names its inodes by FUSE node ID, which is the inode ID.
type Machine struct {
	cfg     Config
	alloc   meta.Allocator
	nodes   map[uint64]*node
	handles map[uint64]*handle
	freeFh  []*handle
	// held is the inodes with handles under the session, which a new owner's re-registration names.
	held   []uint64
	nextFh uint64
	// files is the numbers of the file handles in handles, and changed is set when they, or whether
	// their files lost writes, change.
	files   []uint64
	changed bool
	// ops are the requests in hand, the oldest first.
	ops     []*op
	free    []*op
	waits   map[uint64]wait
	next    uint64
	seq     uint64
	blocked []*op
	plant   plants
	// resending is set from a request the kernel resent after a restart until one it did not.
	resending bool
	// looked is the entry the last LOOKUP read, which an UNLINK or RMDIR of the name until its
	// until takes instead of reading it again, as the kernel looks a file's name up just before.
	// ponytail: one entry; a few when parallel unlinks in one directory miss it.
	looked struct {
		dir, child, mode uint64
		name             []byte
		until            core.Tick
	}
	// pool is the loop's, which READ replies and WRITEs waiting for a raise take their data from.
	pool core.BufPool
	// left is the session lease's time left at the call in hand, and parked the READs whose
	// chunks answered once it had run out, to read again when it runs.
	left   core.Tick
	parked []*op
	// behind are the READs waiting for WRITEs of their bytes sent before them.
	behind []*op
	// tick is the call in hand's ctx.Now.
	tick core.Tick
	// wbBytes is the pool bytes the files' write-back buffers hold.
	wbBytes int
	use     usage
	// locks are the files the mount's lock owners hold or wait on, and sessions the newest
	// session table the node holds, once sessKnown, which says whose lock keys are free. lockVal
	// is the value of the lock keys the daemon writes, naming it among its session's daemons;
	// lockRng draws the waits before refusals, seeded by the session.
	locks        []*fileLocks
	sessions     chunkstore.SessionTable
	sessKnown    bool
	lockVal      []byte
	lockRng      *core.Rand
	locksRefused uint64
	// leftLocks are the locks owners took under a session the mount has left: the fence freed
	// their keys, but each owner's process relies on its lock until it lets go, and may write
	// meanwhile through a file it opens under the next session, so the mount changes nothing.
	leftLocks []Lock
}

// node is what the machine knows of an inode.
type node struct {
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
	// opened is the attributes its last open saw, which say whether the kernel's pages are current.
	opened meta.Attr
	// written is the end of the writes acknowledged since the size was last committed; wrote and
	// lastWrite say whether there were any and the wall-clock time of the last.
	written   uint64
	wrote     bool
	lastWrite int64
	step      uint64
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
	// zeroAt and zeroEnd are the bytes a planted truncate zeroes at the node's next commit.
	zeroAt, zeroEnd uint64
	// xattrs are the heads of the xattrs read with its attributes, held in xbuf until xUntil;
	// xall says they are all of them.
	xattrs []meta.KV
	xbuf   []byte
	xUntil core.Tick
	xall   bool
	wb     wbuf
}

type handle struct {
	ino     uint64
	session uint64
	// file is a file's handle, not a directory's; lost the errno of writes acknowledged and then
	// lost, as by a failed flush or a predecessor that gave the kernel the handle while its file
	// had writes no commit carried, which its next FLUSH or FSYNC fails with. open is the unique
	// of the request that handed it out (Handle.Open), failed that of the request that took its
	// errno (Handle.Failed); unheld once the machine releases it (Handle.Unheld); adopted from a predecessor.
	file, unheld, adopted bool
	lost                  fuseproto.Errno
	open, failed          uint64
	// count is the entries a directory handle returned, the last of its own names last, empty
	// while it returned only "." and "..".
	count uint64
	last  []byte
}

type wait struct {
	o    *op
	slot int
}

// got is one read's answer: the first key's value, and every key and value for a scan.
type got struct {
	v  []byte
	ok bool
}

// The internal requests: a sum of the volume's usage, inode and slot reservations and drains,
// which no FUSE request names.
const (
	opSum fuseproto.Opcode = 1<<32 - 1 - iota
	opReserveInodes
	opReadFree
	opReserveSlots
	opDrain
)

type op struct {
	req fuseproto.Request
	now int64
	// since is when the machine took it.
	since core.Tick
	seq   uint64
	// step is where the request is; pending counts the answers it waits for.
	step    int
	pending int
	got     [4]got
	scan    []meta.KV
	vbuf    []byte
	names   []byte
	data    []byte
	reply   []byte
	// buf holds a READ's reply or a WRITE's data, off the Go heap; data aliases a WRITE's. src
	// holds what a COPY_FILE_RANGE, copy, read while it writes it.
	buf   core.IOBuf
	src   core.IOBuf
	copy  bool
	fetch uint64
	// purgeAt is the sequence at which its read of the file's purge entry was sent.
	purgeAt uint64
	// resolved is a LOOKUP that has read its entry; again a request retried after a check failed;
	// lost a FLUSH or FSYNC that commits and then answers its handle's lost writes' EIO; cached
	// one whose Txn conditions came from the machine's caches, which a failed check sends again
	// from fresh reads, under a replay ID of its own when the check was final.
	resolved bool
	again    bool
	lost     fuseproto.Errno
	cached   bool
	over     uint64
	omode    uint64
	wtime    int64
	fields   [6]meta.Field
	child    uint64
	mode     uint64
	fresh    bool
	slot     uint32
	attr     meta.Attr
	mreq     meta.Request
	fs       meta.FS
	errno    fuseproto.Errno
	// asked is a CREATE that asked for its opener's credentials, known that it has them in creds;
	// trunc one with O_TRUNC that truncates the file it opens as a SETATTR of size 0 would.
	asked, known, trunc bool
	creds               Creds
	// xval is a SETXATTR's value.
	xval []byte
	// anc is a rename's ancestors of its new parent, climb the next to read, and waitP whether
	// its read is out.
	anc   []meta.Ancestor
	climb uint64
	waitP bool
	// local is the errno a resent request decided before its probe, settled one the store
	// answered a Txn of, and replayed one its replay record answered.
	local             fuseproto.Errno
	settled, replayed bool
	// rereads counts a pieced read's reads again from its head.
	rereads int
	// flush is set while a flush of its file's buffer that it sent is in flight, of flushed
	// blocks, failed with flushErr; granting once its WRITE asked the grant to buffer it; sized once
	// its growth of a file counted against the volume's size.
	flush, granting, sized bool
	flushed                uint64
	flushErr               fuseproto.Errno
	// lmode is the mode a lock request gives the session's key, under lsess; intr is set once the
	// kernel interrupts it, and committed once it committed the file's writes before weakening it;
	// lpoll is how long a SETLKW held out by another session waits to read the keys again.
	lmode     byte
	lsess     uint64
	intr      bool
	committed bool
	lpoll     core.Tick
}

// New is a mount's machine.
func New(cfg Config) *Machine {
	m := &Machine{cfg: cfg, nodes: map[uint64]*node{}, handles: map[uint64]*handle{}, waits: map[uint64]wait{}}
	m.nodes[meta.RootInode] = &node{lookups: 1}
	return m
}

// SetSession makes session the one the replay keys of later requests name, as after a fence. It
// drops the old session's writes no commit carried.
func (m *Machine) SetSession(session uint64, out *Output) {
	for _, ino := range m.held {
		n := m.nodes[ino]
		lower(n, ino, 0, out)
		n.wrote = false
		m.unbuffer(n)
	}
	if session != m.cfg.Session {
		m.dropLocks()
	}
	m.cfg.Session, m.held, m.changed = session, m.held[:0], true
}

// asksAttr reports an attribute request for ino in hand that the kernel sent with no attributes
// of ino given with a timeout since: it found the ones it held expired, and holds no newer. A
// resent request does not count: the predecessor that read it may have given ino's attributes
// since, which only it knew.
func (m *Machine) asksAttr(ino uint64) bool {
	n := m.nodes[ino]
	return slices.ContainsFunc(m.ops, func(o *op) bool {
		return (o.req.Opcode == fuseproto.OpGetattr || o.req.Opcode == fuseproto.OpStatx) && o.req.NodeID == ino &&
			o.req.Unique&fuseproto.UniqueResend == 0 && (n == nil || n.given < o.seq)
	})
}

// Pending is the requests in hand.
func (m *Machine) Pending() int { return len(m.ops) }

func (m *Machine) token(o *op, slot int) uint64 {
	m.next++
	m.waits[m.next] = wait{o, slot}
	o.pending++
	return m.next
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

func (m *Machine) newOp() *op {
	var o *op
	if k := len(m.free); k > 0 {
		o, m.free = m.free[k-1], m.free[:k-1]
		if o.step != 0 || o.pending != 0 || o.req.Unique != 0 {
			panic("fsclient: a request was changed after it ended")
		}
	} else {
		o = &op{buf: core.NoBuf, src: core.NoBuf}
	}
	o.since = m.tick
	m.ops = append(m.ops, o)
	return o
}

// done ends o; its reply is already out.
func (m *Machine) done(o *op) {
	for i, p := range m.ops {
		if p == o {
			m.ops = append(m.ops[:i], m.ops[i+1:]...)
			break
		}
	}
	for _, b := range [...]core.IOBuf{o.buf, o.src} {
		if b != core.NoBuf {
			m.pool.Free(b)
		}
	}
	*o = op{src: core.NoBuf, scan: o.scan[:0], vbuf: o.vbuf[:0], xval: o.xval[:0], anc: o.anc[:0], names: o.names[:0], reply: o.reply[:0], fs: o.fs, buf: core.NoBuf, creds: Creds{Groups: o.creds.Groups[:0]}}
	m.free = append(m.free, o)
}

func (m *Machine) fail(o *op, errno fuseproto.Errno, out *Output) {
	if m.fenced(&o.req) {
		errno = EIO
	} else if m.unsure(o) {
		m.probe(o, errno, out)
		return
	}
	var fh uint64
	if o.req.Opcode == fuseproto.OpOpen || o.req.Opcode == fuseproto.OpCreate {
		fh = m.resent(&o.req)
	}
	if o.req.Unique != 0 {
		out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, errno)
	}
	m.end(o, out)
	if fh != 0 && !m.plant.failedOpenKept {
		m.unheld(fh, out)
	}
}

func (m *Machine) empty(o *op, out *Output) {
	switch {
	case o.req.Unique == 0:
	case o.lost != 0:
		out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, o.lost)
	default:
		out.Replies = fuseproto.AppendEmpty(out.Replies, o.req.Unique)
	}
	m.end(o, out)
}

// end ends o once its reply is out, handing its inode to the next request waiting for it.
func (m *Machine) end(o *op, out *Output) {
	m.unlock(o, out)
	write, ino := o.req.Opcode == fuseproto.OpWrite, o.req.NodeID
	m.done(o)
	if write {
		m.wroteFile(ino, out)
	}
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

// Request takes a decoded request read at wall-clock time now, in nanoseconds since the epoch;
// its frame need live only through the call.
func (m *Machine) Request(ctx *core.Context, now int64, r *fuseproto.Request, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	switch r.Opcode {
	case fuseproto.OpForget:
		m.forget(r.NodeID, r.NLookup)
		return
	case fuseproto.OpBatchForget:
		for i := range r.ForgetCount() {
			m.forget(r.Forget(i))
		}
		return
	case fuseproto.OpInterrupt:
		m.interrupt(r.Interrupted, out)
		return
	}
	m.letGo(r)
	m.seq++
	m.resending = r.Unique&fuseproto.UniqueResend != 0
	o := m.newOp()
	o.req, o.now, o.seq = *r, now, m.seq
	o.names = append(append(o.names[:0], r.Name...), r.NewName...)
	o.req.Name, o.req.NewName = o.names[:len(r.Name):len(r.Name)], o.names[len(r.Name):]
	o.req.Data = nil
	if r.Opcode == fuseproto.OpSetxattr {
		o.xval = append(o.xval[:0], r.Data...)
	}
	if r.Opcode != fuseproto.OpLookup && r.NodeID != 0 {
		m.node(r.NodeID).last = m.seq
	}
	m.mutating(o)
	if m.fenced(r) || len(m.leftLocks) > 0 && changes(r) {
		m.fail(o, EIO, out)
		return
	}
	o.lost = m.lost(r)
	if r.Opcode == fuseproto.OpFlush {
		m.unlockOwner(r.NodeID, r.LockOwner, 0, out)
	}
	if r.Opcode == fuseproto.OpRelease {
		m.unlockOpenFile(r.NodeID, r.Fh, out)
	}
	if r.Opcode == fuseproto.OpRelease && r.OpFlags&fuseproto.ReleaseFlockUnlock != 0 {
		m.unlockOwner(r.NodeID, r.LockOwner, meta.LockFlock, out)
	}
	if r.Opcode == fuseproto.OpWrite {
		m.write(o, r.Data, out)
		return
	}
	m.run(o, out)
}

// mutating gives o's Txns its replay key.
func (m *Machine) mutating(o *op) {
	o.mreq = meta.Request{Session: m.cfg.Session, Mount: m.cfg.Mount, ID: o.req.Unique &^ fuseproto.UniqueResend}
	o.fs.Volume, o.fs.CaseIndex, o.fs.Req = m.cfg.Volume, m.cfg.CaseIndex, &o.mreq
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

// oldest is the lowest request ID in hand, or 0, which drops no record, while resending: the
// kernel requeues the dead daemon's requests ahead of every new one, but by hash bucket, not by
// ID (fs/fuse/dev.c fuse_resend), so a lower one may be unread yet.
func (m *Machine) oldest() uint64 {
	if m.resending {
		return 0
	}
	low := uint64(1<<64 - 1)
	for _, o := range m.ops {
		if o.req.Opcode < opReserveSlots {
			low = min(low, o.req.Unique&^fuseproto.UniqueResend)
		}
	}
	return low
}

func (m *Machine) sendTxn(o *op, out *Output) {
	if o.fs.Txn.Replay != nil {
		o.mreq.Oldest = m.oldest()
		o.fs.Txn.Oldest = o.mreq.Oldest
	}
	out.Txns = append(out.Txns, TxnSend{Token: m.token(o, 0), Txn: &o.fs.Txn})
}

// bound appends fs/{volume}/{inode}/{tag}, a range bound no key need equal.
func (m *Machine) bound(dst []byte, inode uint64, tag byte) []byte {
	return append(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(append(dst, meta.SpaceFS), m.cfg.Volume), inode), tag)
}

func (m *Machine) key(dst []byte, inode uint64, tag byte, name []byte) []byte {
	k := meta.Key{Space: meta.SpaceFS, Volume: m.cfg.Volume, Inode: inode, Tag: tag, Name: name}
	if tag >= meta.SlotNext {
		k.Inode, k.Name, k.ID = inode>>meta.SeqBits<<meta.SeqBits, nil, inode
	}
	dst, _ = meta.AppendKey(dst, &k)
	return dst
}

// get reads one key into o's slot.
func (m *Machine) get(o *op, slot int, inode uint64, tag byte, name []byte, out *Output) {
	start := len(o.vbuf)
	o.vbuf = m.key(o.vbuf, inode, tag, name)
	k := o.vbuf[start:len(o.vbuf):len(o.vbuf)]
	o.vbuf = append(append(o.vbuf, k...), 0)
	out.Reads = append(out.Reads, Read{Token: m.token(o, slot), Start: k, End: o.vbuf[start+len(k) : len(o.vbuf) : len(o.vbuf)], Limit: 1})
}

// ReadDone answers Read token with the keys found and their values, which need live only through the call.
func (m *Machine) ReadDone(ctx *core.Context, token uint64, kvs []meta.KV, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	if w.slot == attrSlot {
		m.tookScan(o, kvs)
	} else if w.slot < 0 {
		for _, kv := range kvs {
			start := len(o.vbuf)
			o.vbuf = append(append(o.vbuf, kv.Key...), kv.Value...)
			o.scan = append(o.scan, meta.KV{Key: o.vbuf[start : start+len(kv.Key)], Value: o.vbuf[start+len(kv.Key) : len(o.vbuf)]})
		}
	} else if len(kvs) > 0 {
		start := len(o.vbuf)
		o.vbuf = append(o.vbuf, kvs[0].Value...)
		o.got[w.slot] = got{o.vbuf[start:len(o.vbuf):len(o.vbuf)], true}
	} else {
		o.got[w.slot] = got{}
	}
	m.run(o, out)
}

// ReadFailed fails Read token with an error that lasts: its request is answered EIO once every
// other answer it waits for is in.
func (m *Machine) ReadFailed(ctx *core.Context, token uint64, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	w.o.pending--
	w.o.errno = EIO
	m.run(w.o, out)
}

// OpenerDone hands the CREATE that asked Opener token its opener's credentials, nil when they
// could not be read, as of a process that exited, which answers EACCES.
func (m *Machine) OpenerDone(ctx *core.Context, token uint64, c *Creds, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	o.known = c != nil
	if c != nil {
		o.creds.Groups, o.creds.Override = append(o.creds.Groups[:0], c.Groups...), c.Override
	}
	m.run(o, out)
}

// errResend reports a Txn answer that promises nothing about whether it applied, so it goes again.
func errResend(err error) bool {
	return errors.Is(err, raft.ErrProposalDropped) || errors.Is(err, meta.ErrOverloaded)
}

// TxnDone settles TxnSend token with its Result or error.
func (m *Machine) TxnDone(ctx *core.Context, token uint64, r *meta.Result, err error, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	if errResend(err) {
		m.sendTxn(o, out)
		return
	}
	switch o.req.Opcode {
	case opReserveInodes:
		if err == nil && r.FailedCheck == -1 && len(r.Updated) == 1 {
			m.alloc.InodesReserved(o.slot, r.Updated[0])
		} else {
			m.alloc.InodesFailed(o.slot)
		}
		m.internalDone(o, out)
		return
	case opReserveSlots:
		if err == nil && r.FailedCheck == -1 && len(r.Updated) == 1 {
			m.alloc.SlotsReserved(r.Updated[0], m.cfg.SlotLimit)
		} else {
			m.alloc.SlotsFailed()
		}
		m.internalDone(o, out)
		return
	}
	if err != nil {
		m.fail(o, EIO, out)
		return
	}
	o.settled, o.replayed = true, r.Replayed
	// A resent request's replayed failure indexes the Txn of a first send that may have been
	// another process's, which this one, rebuilt from what it read, need not match. That send
	// applied nothing, so the request runs again, under an ID whose record decides.
	f := r.FailedCheck
	foreign := f >= 0 && r.Replayed && o.req.Unique&fuseproto.UniqueResend != 0
	if foreign && o.mreq.ID&1 == 0 {
		o.again, o.local = true, 0
		m.rerun(o, EIO, out)
		return
	} else if f >= 0 && o.local != 0 {
		m.fail(o, o.local, out)
		return
	} else if foreign {
		m.fail(o, EIO, out)
		return
	} else if f >= 0 && o.cached && o.fs.Txn.Ops[f].Final && o.fs.Txn.Ops[f].Kind != meta.OpCheckEmpty {
		o.again = true
		m.rerun(o, EIO, out)
		return
	} else if f >= 0 {
		c := &o.fs.Txn.Ops[f]
		switch {
		case !c.Final:
			o.step, o.again = 0, true
			m.run(o, out)
		case c.Kind == meta.OpCheckEmpty:
			m.fail(o, ENOTEMPTY, out)
		case c.Absent && o.req.Opcode == fuseproto.OpCreate && o.req.Flags&oExcl == 0 && entryKey(c.Key):
			o.step = createOpen
			m.run(o, out)
		case c.Absent:
			m.fail(o, EEXIST, out)
		default:
			m.fail(o, ENOENT, out)
		}
		return
	}
	if r.Replayed && made(o) && len(r.Updated) > 0 {
		o.child, o.fresh, o.step = r.Updated[len(r.Updated)-1], false, createReplayed
		m.get(o, 0, o.child, meta.InodeAttr, nil, out)
		return
	}
	o.step = -1
	m.run(o, out)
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

// entryKey reports a directory entry's key, which a case index's folded key is not.
func entryKey(key []byte) bool {
	var k meta.Key
	return meta.DecodeKey(key, &k) == nil && k.Tag == meta.InodeEntry
}

// failed ends o, whose Read failed: a drain unanswered, which its owner asks again; an internal
// read of the shard's f key as a slot reservation that got no answer; any other request with its
// errno.
func (m *Machine) failed(o *op, out *Output) {
	if o.req.Opcode == opDrain {
		m.node(o.req.NodeID).draining = false
		m.end(o, out)
		return
	}
	if o.req.Opcode == opSum {
		m.sumEnded(o, out)
		return
	}
	if o.req.Opcode == opReadFree {
		m.alloc.SlotsFailed()
		m.internalDone(o, out)
		return
	}
	m.fail(o, o.errno, out)
}

func (m *Machine) internalDone(o *op, out *Output) {
	m.done(o)
	b := m.blocked
	m.blocked = nil
	for _, p := range b {
		m.run(p, out)
	}
}

// run moves o on from its step, once every answer it waits for is in.
func (m *Machine) run(o *op, out *Output) {
	if o.pending > 0 {
		return
	}
	if o.errno != 0 {
		m.failed(o, out)
		return
	}
	if o.step == 0 {
		o.vbuf, o.scan = o.vbuf[:0], o.scan[:0]
	}
	switch o.req.Opcode {
	case opSum:
		m.sumStep(o, out)
	case opDrain:
		m.drain(o, out)
	case opReadFree:
		m.alloc.FreeRead(o.got[0].ok)
		if m.alloc.Free() {
			m.done(o)
			m.internal(opReserveSlots, 0, out)
		} else {
			m.internalDone(o, out)
		}
	case fuseproto.OpLookup:
		m.lookup(o, out)
	case fuseproto.OpGetattr, fuseproto.OpStatx:
		m.getattr(o, out)
	case fuseproto.OpOpen:
		m.open(o, out)
	case fuseproto.OpOpendir:
		out.Replies = fuseproto.AppendOpen(out.Replies, o.req.Unique, fuseproto.Open{Fh: m.handle(o.req.NodeID, false)})
		m.done(o)
	case fuseproto.OpReaddirplus:
		m.readdir(o, out)
	case fuseproto.OpRelease, fuseproto.OpReleasedir:
		m.release(o, out)
	case fuseproto.OpStatfs:
		m.statfs(o, out)
	case fuseproto.OpCreate, fuseproto.OpMkdir, fuseproto.OpSymlink, fuseproto.OpMknod:
		if o.trunc {
			m.setattr(o, out)
			return
		}
		m.create(o, out)
	case fuseproto.OpUnlink, fuseproto.OpRmdir:
		m.unlink(o, out)
	case fuseproto.OpRename:
		m.rename(o, out)
	case fuseproto.OpLink:
		m.link(o, out)
	case fuseproto.OpReadlink:
		m.readlink(o, out)
	case fuseproto.OpGetxattr:
		m.getxattr(o, out)
	case fuseproto.OpListxattr:
		m.listxattr(o, out)
	case fuseproto.OpSetxattr, fuseproto.OpRemovexattr:
		m.setxattr(o, out)
	case fuseproto.OpSetattr:
		m.setattr(o, out)
	case fuseproto.OpRead:
		m.read(o, out)
	case fuseproto.OpWrite:
		m.raised(o, out)
	case fuseproto.OpFlush, fuseproto.OpFsync:
		m.commit(o, out)
	case fuseproto.OpSetlk, fuseproto.OpSetlkw:
		m.setlk(o, out)
	case fuseproto.OpGetlk:
		m.getlk(o, out)
	default:
		m.perCall(o, out)
	}
}
