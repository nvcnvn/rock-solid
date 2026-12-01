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
	// Poll holds the Read for PurgePoll before it is sent.
	Poll bool
}

// TxnSend is a Txn to send, which stays unchanged until TxnDone settles Token.
type TxnSend struct {
	Token uint64
	Txn   *meta.Txn
}

// ChunkCall is a chunk-client call: Read N bytes at Off of File, or write Data there, which
// aliases the request's frame or the machine's memory until the call is made.
type ChunkCall struct {
	Token uint64
	Read  bool
	File  chunkstore.File
	Off   uint64
	N     uint32
	Data  []byte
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
	// lastingMissing takes a Read answered with an error that lasts as finding no key.
	lastingMissing bool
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
	// pool is the loop's, which READ replies and WRITEs waiting for a raise take their data from.
	pool core.BufPool
	// left is the session lease's time left at the call in hand, and parked the READs whose
	// chunks answered once it had run out, to read again when it runs.
	left   core.Tick
	parked []*op
	// tick is the call in hand's ctx.Now.
	tick core.Tick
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
}

type handle struct {
	ino     uint64
	session uint64
	// file is a file's handle, not a directory's; lost one a predecessor gave the kernel while its
	// file had writes no commit carried, which its next FLUSH or FSYNC fails with EIO. open
	// is the unique of the request that handed it out (Handle.Open), failed that of the request
	// that took its EIO (Handle.Failed).
	file, lost   bool
	open, failed uint64
	// count is the entries a directory handle returned, the last of them named last.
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

// The internal requests: inode and slot reservations, which no FUSE request names.
const (
	opReserveInodes fuseproto.Opcode = 1<<32 - 1 - iota
	opReadFree
	opReserveSlots
	opDrain
)

type op struct {
	req fuseproto.Request
	now int64
	seq uint64
	// step is where the request is; pending counts the answers it waits for.
	step    int
	pending int
	got     [4]got
	scan    []meta.KV
	vbuf    []byte
	names   []byte
	data    []byte
	reply   []byte
	// buf holds a READ's reply or a WRITE's data, off the Go heap; data aliases a WRITE's.
	buf   core.IOBuf
	fetch uint64
	// purgeAt is the sequence at which its read of the file's purge entry was sent.
	purgeAt uint64
	// resolved is a LOOKUP that has read its entry; again a request retried after a check failed;
	// lost a FLUSH or FSYNC that commits and then answers its handle's lost writes' EIO.
	resolved bool
	again    bool
	lost     bool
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
	}
	m.cfg.Session, m.held, m.changed = session, m.held[:0], true
}

// asksAttr reports an attribute request for ino in hand that the kernel sent with no attributes
// of ino given with a timeout since: it found the ones it held expired, and holds no newer.
func (m *Machine) asksAttr(ino uint64) bool {
	n := m.nodes[ino]
	return slices.ContainsFunc(m.ops, func(o *op) bool {
		return (o.req.Opcode == fuseproto.OpGetattr || o.req.Opcode == fuseproto.OpStatx) && o.req.NodeID == ino && (n == nil || n.given < o.seq)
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
	} else {
		o = &op{buf: core.NoBuf}
	}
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
	if o.buf != core.NoBuf {
		m.pool.Free(o.buf)
	}
	*o = op{scan: o.scan[:0], vbuf: o.vbuf[:0], xval: o.xval[:0], anc: o.anc[:0], names: o.names[:0], reply: o.reply[:0], fs: o.fs, buf: core.NoBuf, creds: Creds{Groups: o.creds.Groups[:0]}}
	m.free = append(m.free, o)
}

func (m *Machine) fail(o *op, errno fuseproto.Errno, out *Output) {
	if m.fenced(&o.req) {
		errno = EIO
	} else if m.unsure(o) {
		m.probe(o, errno, out)
		return
	}
	out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, errno)
	m.end(o, out)
}

func (m *Machine) empty(o *op, out *Output) {
	if o.lost {
		out.Replies = fuseproto.AppendError(out.Replies, o.req.Unique, EIO)
	} else {
		out.Replies = fuseproto.AppendEmpty(out.Replies, o.req.Unique)
	}
	m.end(o, out)
}

// end ends o once its reply is out, handing its inode to the next request waiting for it.
func (m *Machine) end(o *op, out *Output) {
	m.unlock(o, out)
	m.done(o)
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
	}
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
	if m.fenced(r) {
		m.fail(o, EIO, out)
		return
	}
	o.lost = m.lost(r)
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

func (m *Machine) internal(kind fuseproto.Opcode, slot uint32, out *Output) *op {
	o := m.newOp()
	o.req.Opcode, o.slot = kind, slot
	o.fs.Volume, o.fs.CaseIndex, o.fs.Req = m.cfg.Volume, false, nil
	switch kind {
	case opReserveInodes:
		_ = o.fs.ReserveInodes(slot)
		m.sendTxn(o, out)
	case opReadFree:
		m.get(o, 0, 0, meta.SlotFree, nil, out)
	case opReserveSlots:
		_ = o.fs.ReserveSlots(0)
		m.sendTxn(o, out)
	}
	return o
}

func (m *Machine) needSlots(out *Output) {
	if !m.alloc.NeedSlots() {
		return
	}
	if m.alloc.Free() {
		m.internal(opReserveSlots, 0, out)
	} else {
		m.internal(opReadFree, 0, out)
	}
}

// inode takes a new inode ID in dir's slot, or for a directory sequence 1 of a fresh slot;
// false holds the request until a reservation lands.
func (m *Machine) inode(o *op, dir bool, out *Output) bool {
	if dir {
		s, ok := m.alloc.Slot()
		m.needSlots(out)
		if ok {
			o.child, o.fresh, o.slot = uint64(s)<<meta.SeqBits|1, true, s
			return true
		}
		if !m.alloc.NoSlots() {
			m.blocked = append(m.blocked, o)
			return false
		}
	}
	slot := uint32(o.req.NodeID >> meta.SeqBits)
	id, ok := m.alloc.Inode(slot)
	if m.alloc.NeedInodes(slot) {
		m.internal(opReserveInodes, slot, out)
	}
	if !ok {
		m.blocked = append(m.blocked, o)
		return false
	}
	o.child = id
	return true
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
		out.Replies = fuseproto.AppendStatfs(out.Replies, o.req.Unique, &fuseproto.Statfs{Blocks: 1 << 40, Bfree: 1 << 40, Bavail: 1 << 40, Files: 1 << 40, Ffree: 1 << 40, Bsize: core.BlockSize, NameLen: NameMax, Frsize: core.BlockSize})
		m.done(o)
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
	default:
		m.perCall(o, out)
	}
}

// perCall answers the opcodes whose ENOSYS the kernel would remember for the mount's life.
func (m *Machine) perCall(o *op, out *Output) {
	switch o.req.Opcode {
	case fuseproto.OpAccess, fuseproto.OpFsyncdir:
		m.empty(o, out)
	case fuseproto.OpRename2:
		m.fail(o, EINVAL, out)
	case fuseproto.OpTmpfile:
		m.fail(o, EOPNOTSUPP, out)
	default:
		m.fail(o, fuseproto.ENOSYS, out)
	}
}

// timeouts are the cache times of an entry and the attributes of ino, of mode, none reaching past
// the session lease.
func (m *Machine) timeouts(ino, mode uint64) (entry, attr timeout) {
	t := m.cacheFor()
	a := timeout{uint64(t) / 1_000_000, uint32(uint64(t)%1_000_000) * 1000}
	if t > 0 {
		m.node(ino).given = m.seq
	}
	if mode&meta.ModeType == meta.ModeFile && !m.plant.entryCached {
		return timeout{}, a
	}
	return a, a
}

// cacheFor is how long the kernel may cache what a reply gives now, and the machine an inode's xattrs read now.
func (m *Machine) cacheFor() core.Tick {
	if m.cfg.Strict {
		return 0
	}
	if m.plant.attrPastLease {
		return cacheTime
	}
	return min(cacheTime, remaining(m.left, leaseSlack))
}

// remaining is the time from now to end, 0 once it passed.
func remaining(end, now core.Tick) core.Tick {
	if end > now {
		return end - now
	}
	return 0
}

// timeout is a cache time as FUSE gives it, in seconds and nanoseconds.
type timeout struct {
	sec  uint64
	nsec uint32
}

// cacheTime is an entry's and attributes' cache time, and leaseSlack what a timeout keeps from
// the lease's end, which the timeout counts from the pass's clock reading: the kernel rounds it up
// to a whole jiffy and trusts it through that jiffy, so up to two ticks past it, 20 ms at the
// lowest HZ. The kernel counts it from when the requesting thread wakes after the reply, which
// scheduling delay or a CFS quota can put up to 100 ms later; no constant here bounds that, the
// 1 s core.ResumeThreshold the session's holder takes off the lease absorbs it.
const (
	cacheTime  core.Tick = 1_000_000
	leaseSlack core.Tick = 25_000
)

func split(t int64) (uint64, uint32) {
	s, ns := t/1e9, t%1e9
	if ns < 0 {
		s, ns = s-1, ns+1e9
	}
	return uint64(s), uint32(ns)
}

func fuseAttr(ino uint64, a *meta.Attr) fuseproto.Attr {
	f := fuseproto.Attr{Ino: ino, Size: a.Size, Blocks: (a.Size + 511) / 512, Mode: uint32(a.Mode), Nlink: uint32(a.Nlink), UID: uint32(a.UID), GID: uint32(a.GID), Blksize: core.BlockSize}
	if device(a.Mode) {
		f.Size, f.Blocks, f.Rdev = 0, 0, uint32(a.Size)
	}
	f.Atime, f.AtimeNsec = split(a.Atime)
	f.Mtime, f.MtimeNsec = split(a.Mtime)
	f.Ctime, f.CtimeNsec = split(a.Ctime)
	return f
}

func (m *Machine) entry(ino uint64, a *meta.Attr) fuseproto.Entry {
	ev, av := m.timeouts(ino, a.Mode)
	return fuseproto.Entry{NodeID: ino, EntryValid: ev.sec, EntryValidNsec: ev.nsec, AttrValid: av.sec, AttrValidNsec: av.nsec, Attr: fuseAttr(ino, a)}
}
