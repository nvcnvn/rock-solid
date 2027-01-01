package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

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
	// At, when not 0, is the only version of the chunk a Punch is for.
	At uint64
	// Granted marks a flush of buffered bytes, under the node's space grant.
	Granted bool
}

// PurgePoll is how long a Mount holds a polled Read that names no wait, and how long an extension
// waits between its looks at the purge a truncate left pending once it has waited that long.
const PurgePoll = core.Tick(10_000)

// PurgePollMin is how long an extension waits between its looks at a pending purge for its first
// PurgePoll: the purger runs one within a few round trips and fsyncs once nothing else is queued,
// and the wait past the purge's end is at most this.
const PurgePollMin = core.Tick(1_000)

// The steps of a WRITE.
const (
	writeReread = iota + 10
	writeRaise
	writeChunk
	writeLanded
	writePurge
	writeFlush
	writeQuota
	writeAppend
	writeClear
)

// The open flags the kernel sends in each WRITE's flags: O_APPEND, O_DSYNC, which O_SYNC and
// RWF_DSYNC set too, and O_DIRECT, as x86 and as arm64 number it, where the other bit is
// O_DIRECTORY, which no file open for writing has.
const (
	openAppend = 0o2000
	openDsync  = 0o10000
	openDirect = 0o40000 | 0o200000
)

func (m *Machine) file(ino uint64) chunkstore.File {
	return chunkstore.File{Pool: m.cfg.Pool, Volume: core.VolumeID(m.cfg.Volume), Inode: core.InodeID(ino)}
}

// dataIno is the inode whose bytes o reads or writes: its own, or for a CREATE that truncates, the file it
// opens.
func (m *Machine) dataIno(o *op) uint64 {
	if o.trunc {
		return o.child
	}
	return o.req.NodeID
}

// chunks sends one chunk-client call for o, which waits for a completion per chunk it covers.
func (m *Machine) chunks(o *op, c ChunkCall, out *Output) {
	ino := m.dataIno(o)
	if m.plant.flushesDir {
		ino = o.req.NodeID
	}
	c.Token, c.File = m.token(o, 0, waitChunk), m.file(ino)
	n := c.len()
	o.pending += int((c.Off+n-1)/core.ChunkSize - c.Off/core.ChunkSize)
	o.writing, o.chunk = !c.Read, uint32(c.Off/core.ChunkSize)
	out.Chunks = append(out.Chunks, c)
}

// len is the bytes c covers.
func (c *ChunkCall) len() uint64 {
	switch {
	case c.Read:
		return uint64(c.N)
	case c.Punch != 0:
		return c.Punch
	}
	return uint64(len(c.Data))
}

// past reports that a write of o's reaches a chunk n's attributes do not hold: at or past
// alloc_end, or in the hole.
func past(o *op, n *node) bool {
	return !n.attr.Holds(o.req.Offset/core.ChunkSize, (o.req.Offset+uint64(o.req.Size)-1)/core.ChunkSize)
}

// extends reports that a write of o's reaches past the size n holds.
func extends(o *op, n *node) bool { return o.req.Offset+uint64(o.req.Size) > n.attr.Size }

// unpurged reports that an extension of n waits to read the file's purge entry absent.
func (m *Machine) unpurged(n *node) bool { return n.cleared <= n.lowered && !m.plant.extendOverPurge }

// purge reads ino's purge entry into o's slot 3, when poll after PurgePollMin, or PurgePoll once o
// has polled that long. A poll through a handle of a session the mount has left fails o EIO
// instead: the owner closed the handle's open at the fence, so the file may be freed, its purge
// entry put after the open.
func (m *Machine) purge(o *op, ino uint64, poll bool, out *Output) {
	if poll && m.fenced(&o.req) {
		m.fail(o, EIO, out)
		return
	}
	m.get(o, 3, ino, meta.SlotPurge, nil, out)
	if poll {
		after := PurgePollMin
		if o.ppoll >= PurgePoll {
			after = PurgePoll
		}
		o.ppoll += after
		out.Reads[len(out.Reads)-1].Poll, out.Reads[len(out.Reads)-1].After = true, after
	}
	o.purgeAt = m.seq
}

// purged takes what purge read: whether the file has no purge pending. A fenced request's answer
// is taken as pending, so that its poll fails it EIO: its node may be gone.
func (m *Machine) purged(o *op, n *node) bool {
	if o.got[3].ok && !m.plant.extendOverPurge || m.fenced(&o.req) {
		return false
	}
	n.cleared = max(n.cleared, o.purgeAt+1)
	return true
}

// extend builds o's Txn replacing ino's attributes a with b: Extend when b's size is larger,
// SetAttr under extendOverPurge or otherwise.
func (m *Machine) extend(o *op, ino uint64, a, b *meta.Attr) error {
	if b.Size > a.Size && !m.plant.extendOverPurge {
		err := o.fs.Extend(ino, a, b)
		if m.plant.sizeUnchecked {
			o.fs.Txn.Ops = slices.DeleteFunc(o.fs.Txn.Ops, func(c meta.Op) bool { return c.Kind == meta.OpCheckField && c.Off == meta.AttrSize })
		}
		return err
	}
	return o.fs.SetAttr(ino, a, b, nil)
}

// raise builds o's Txn raising ino's alloc_end from a to b: one that commits only while no purge
// is pending, so a raise that failed its check reads the purge entry beside the attributes it
// reads again, rather than after them, and the next raise is built a round trip after them, not
// two; SetAttr under extendOverPurge.
func (m *Machine) raise(o *op, ino uint64, a, b *meta.Attr) error {
	if m.plant.extendOverPurge {
		return o.fs.SetAttr(ino, a, b, nil)
	}
	return o.fs.Extend(ino, a, b)
}

// errnoOf is a failed chunk write's errno: ENOSPC for space, EIO otherwise.
func errnoOf(s chunkstore.Status) fuseproto.Errno {
	if s == chunkstore.StatusNoSpace {
		return ENOSPC
	}
	return EIO
}

// write writes data through to its chunks' primaries, raising the allocation first when it
// reaches a chunk the allocation does not hold: a crash between would leave a chunk that the
// inode's purge, which frees the allocation's chunks, misses. While a drain of the file runs it
// waits behind it as a raise does, so it is sent under the attributes the drain takes, and an
// extension or a raise, which commits the node's writes past the size, waits for a purge a
// truncate the node took may have left pending, which would zero them. One past a gap that may
// hold bytes looks at them first.
func (m *Machine) write(o *op, data []byte, out *Output) {
	if len(data) > 0 && m.appending(o, data, out) {
		return
	}
	end := o.req.Offset + uint64(len(data))
	switch {
	case len(data) == 0:
		out.Replies = fuseproto.AppendWrite(out.Replies, o.req.Unique, 0)
		m.end(o, out)
		return
	case end < o.req.Offset || end > core.ChunkSize<<32:
		m.fail(o, EFBIG, out)
		return
	}
	o.req.Size = uint32(len(data))
	n := m.node(o.req.NodeID)
	if !m.fits(o, n, end, data, out) {
		return
	}
	if !m.mustSync(o) && m.buffer(o, n, data) {
		m.buffered(o, n, out)
		return
	}
	if n.wb.buf == core.NoBuf && !past(o, n) && !n.draining && (!extends(o, n) || !m.unpurged(n) && !m.gap(o, n, o.req.NodeID, o.req.Offset)) || m.plant.raiseAfterWrite {
		o.step = writeChunk
		m.wroteAt(o, trace.FileSent, o.req.Offset, end)
		m.through(o)
		o.wctime = n.attr.Ctime
		m.chunks(o, ChunkCall{Off: o.req.Offset, Data: data}, out)
		return
	}
	if !m.hold(o, len(data), out) {
		return
	}
	o.data = m.pool.Bytes(o.buf)[:len(data)]
	copy(o.data, data)
	o.step = writeRaise
	m.run(o, out)
}

// raised moves a WRITE on: its wait for the file's purge, its alloc_end raise, by 1, 2, 4, … up
// to 16 chunks a file, committing the size written so far, then its chunk write. A direct WRITE's
// commits the size as of the raise before it: what came since may be a part of its own call, which the
// kernel undoes if the call fails.
func (m *Machine) raised(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	switch o.step {
	case writeAppend:
		if m.older(o, ino) {
			m.fetch(o, ino, false, out)
			return
		}
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
		n.appendFetch = false
		if !m.placedBefore(o) {
			m.place(o, n)
		}
		if o.req.Offset+uint64(o.req.Size) > core.ChunkSize<<32 {
			m.fail(o, EFBIG, out)
			return
		}
		fallthrough
	case writeQuota:
		if m.fits(o, n, o.req.Offset+uint64(o.req.Size), nil, out) {
			o.step = writeRaise
			m.raised(o, out)
		}
	case 0:
		m.fetch(o, ino, false, out)
		if o.again {
			m.purge(o, ino, false, out)
		}
		o.step = writeReread
	case writeReread:
		if m.older(o, ino) {
			m.fetch(o, ino, false, out)
			return
		}
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
		o.step = writeRaise
		fallthrough
	case writeRaise:
		if !m.lock(o, n) || !m.flush(o, n, out) {
			return
		}
		retry := o.again && past(o, n)
		if retry && !m.purged(o, n) || !retry && (extends(o, n) || past(o, n)) && m.unpurged(n) {
			m.unlock(o, out)
			o.step = writePurge
			m.purge(o, ino, retry, out)
			return
		}
		if m.looks(o, n, ino, o.req.Offset, out) {
			return
		}
		if !past(o, n) {
			m.landed(o, n, out)
			return
		}
		a := n.attr
		inc := max(n.step, 1)
		b := a
		b.Raise(o.req.Offset/core.ChunkSize, (o.req.Offset+uint64(o.req.Size)-1)/core.ChunkSize, inc)
		b.Size = max(a.Size, n.written)
		if m.undoesWrite(o) {
			b.Size = max(a.Size, min(n.written, n.raised))
		}
		o.step = writeRaise
		if m.clears(o, n, &b, out) {
			return
		}
		o.attr = b
		n.carries(b.Size)
		if b.Size > a.Size {
			m.sent(o, trace.FileRaise, ino, b.Size, a.Size)
		}
		m.build(o, m.raise(o, ino, &a, &b), out)
	case writePurge:
		if !m.purged(o, n) {
			m.purge(o, ino, true, out)
			return
		}
		o.step = writeRaise
		m.raised(o, out)
	case writeClear:
		if m.older(o, ino) {
			m.fetch(o, ino, false, out)
			return
		}
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
		o.step = writeRaise
		if sameSpace(&o.clear.from, &n.attr) {
			m.punchFound(o, out)
			return
		}
		m.raised(o, out)
	case writeFlush:
		m.unlock(o, out)
		o.step = writeLanded
		m.landed(o, n, out)
	case -1:
		if o.foreign() && past(o, n) {
			m.recommit(o, out)
			return
		}
		// Its Txn compares no mtime, which another node's commit may have moved.
		o.attr.Mtime = max(o.attr.Mtime, n.attr.Mtime)
		if !m.passed(n, &o.attr) {
			m.bring(n, &n.attr, &o.attr)
		}
		if !m.plant.commitKeepsClaim {
			m.sizeStored(n)
		}
		m.answered(o, trace.FileCommitted, o.attr.Size)
		n.step, n.raised = min(maxRaise, max(n.step, 1)*2), n.written
		m.keep(n)
		m.landed(o, n, out)
	}
}

// landed sends o's chunk write once alloc_end covers it, or answers a write already sent. A
// write whose handle's session the mount left during its raise fails rather than send its data
// under the new session, as the owner no longer counts the open. It lets go of the inode only once
// the write is sent or buffered, as a drain waiting for the inode answers for the writes it finds.
// One that others wait behind is sent: buffered, the next would have to flush it first, and writes
// at scattered offsets would go one at a time.
func (m *Machine) landed(o *op, n *node, out *Output) {
	if o.step == writeLanded || m.plant.raiseAfterWrite && o.data == nil {
		if m.mustSync(o) {
			m.syncWrite(o, out)
			return
		}
		out.Replies = fuseproto.AppendWrite(out.Replies, o.req.Unique, o.req.Size)
		m.end(o, out)
		return
	}
	if m.fenced(&o.req) {
		m.fail(o, EIO, out)
		return
	}
	if len(n.queue) == 0 && !m.mustSync(o) && m.buffer(o, n, o.data) {
		m.buffered(o, n, out)
		return
	}
	if m.plant.raiseLetsGo {
		m.unlock(o, out)
	}
	o.step = writeChunk
	m.wroteAt(o, trace.FileSent, o.req.Offset, o.req.Offset+uint64(o.req.Size))
	m.through(o)
	o.wctime = n.attr.Ctime
	m.chunks(o, ChunkCall{Off: o.req.Offset, Data: o.data}, out)
	m.unlock(o, out)
}

// mustSync reports a WRITE that must be durable at its answer and that no FSYNC follows: O_DSYNC
// through a direct handle (fuse_direct_write_iter), or by asynchronous O_DIRECT (fuse_aio_complete),
// which looks as the synchronous one does. After any other the kernel sends an FSYNC. It is sent
// through, never buffered, so that its error is its own: the kernel fails an O_DIRECT call when any
// of its WRITEs fails (fuse_get_res_by_io), and one through a direct handle returns the bytes before
// it (fuse_direct_io), so the program hears of each and nothing is owed to a later call. What the file
// lost before it reports too, as the FSYNC would (lostToWrite).
func (m *Machine) mustSync(o *op) bool {
	if o.req.Flags&openDsync == 0 || o.copy {
		return false
	}
	h := m.handles[o.req.Fh]
	return o.req.Flags&openDirect != 0 || h != nil && h.direct
}

// syncWrite goes on with o, a WRITE whose bytes the node counts, as the FSYNC no kernel sends for it.
// Its Txn has no replay record, as the WRITE's own raise may have left one under the request's ID.
func (m *Machine) syncWrite(o *op, out *Output) {
	o.req.Opcode, o.write, o.step, o.again, o.fs.Req = fuseproto.OpFsync, true, 0, false, nil
	o.lost = m.lostToWrite(&o.req)
	m.synced(o, trace.FileSync)
	m.wroteFile(o.req.NodeID, out)
	m.commit(o, out)
}

// wrote takes a WRITE's chunk completions. One whose handle's session the mount left since is
// not counted for a commit.
func (m *Machine) wrote(o *op, out *Output) {
	if o.errno != 0 {
		if m.plant.refusedCounted && o.errno == ENOSPC && !m.fenced(&o.req) {
			m.count(o, m.node(o.req.NodeID))
		}
		m.wroteAt(o, trace.FileUnwritten, o.req.Offset, o.req.Offset+uint64(o.req.Size))
		m.fail(o, o.errno, out)
		return
	}
	n := m.node(o.req.NodeID)
	if m.fenced(&o.req) {
		m.wroteAt(o, trace.FileUnwritten, o.req.Offset, o.req.Offset+uint64(o.req.Size))
	} else {
		m.count(o, n)
	}
	if m.plant.raiseAfterWrite && past(o, n) {
		o.data, o.step = nil, writeRaise
		m.raised(o, out)
		return
	}
	o.step = writeLanded
	m.landed(o, n, out)
}

// read reads through to the chunks, clamped to the file's size as the node holds it, read first
// when it holds none, as for a successor's adopted handle: a short answer cuts the kernel's size.
// What chunks answer once the session lease ran out is not served: an owner may have fenced the
// session and freed the file, its purge zeroing the bytes, so the read waits to read again (Leased). So it
// does with attributes or a purge entry read by then: they may be of the freed file, and end the read short.
// A chunk outside a restored file's allocation reads as zeros once the attributes, read again, still
// leave it out, as another node adds a chunk before it writes there.
// It waits first for the WRITEs of its bytes the kernel sent before it, whose pages the kernel
// may have dropped after it copied them in.
func (m *Machine) read(o *op, out *Output) {
	if o.step == 0 && o.req.Opcode == fuseproto.OpRead && !m.plant.readPastWrite && m.behindWrite(o) {
		m.behind = append(m.behind, o)
		return
	}
	if o.step == writeChunk {
		if o.errno != 0 {
			m.fail(o, o.errno, out)
			return
		}
		if m.left == 0 {
			m.pool.Free(o.buf)
			o.buf, o.step = core.NoBuf, 0
			m.parked = append(m.parked, o)
			return
		}
		if o.copy {
			m.copied(o, out)
			return
		}
		if m.plant.readFromBuffer {
			m.overlay(o)
		}
		fuseproto.PutDataReply(m.pool.Bytes(o.buf)[:fuseproto.OutHeaderSize+int(o.req.Size)], o.req.Unique)
		out.Data = append(out.Data, o.buf)
		o.buf = core.NoBuf
		m.done(o)
		return
	}
	if m.left == 0 && (o.step == writeReread || o.step == writePurge) {
		o.step, o.purgeAt = 0, 0
		m.parked = append(m.parked, o)
		return
	}
	ino := o.req.NodeID
	if n := m.node(ino); o.step == writeFlush || o.step == 0 && n.wb.buf != core.NoBuf && !m.plant.readFromBuffer {
		o.step = writeFlush
		if !m.lock(o, n) || !m.flush(o, n, out) {
			return
		}
		m.unlock(o, out)
		o.step = 0
	}
	if m.fenced(&o.req) {
		m.fail(o, EIO, out)
		return
	}
	if h := m.handles[o.req.Fh]; h != nil && h.lost != 0 {
		if m.plant.lostReadShort && !o.copy {
			m.empty(o, out)
			return
		}
		m.failFor(o, causeLost, h.lost, out)
		return
	}
	if h := m.handles[o.req.Fh]; m.unreadable(ino) || h != nil && (m.unsynced(h) || !h.direct && !o.copy && m.untoldCached(m.node(ino), ino)) {
		m.failFor(o, causeLost, EIO, out)
		return
	}
	switch n := m.node(ino); {
	case o.step == writeReread && m.older(o, ino):
		m.fetch(o, ino, false, out)
		return
	case o.step == writeReread:
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
	case o.step == 0 && (n.attr.Mode == 0 || n.refetch):
		m.fetch(o, ino, false, out)
		o.step = writeReread
		return
	}
	at := o.step
	o.step = writePurge
	size, wait := m.served(o, m.node(ino), ino, o.req.Offset+uint64(o.req.Size), out)
	if wait {
		return
	}
	o.step = at
	switch {
	case (o.req.Offset >= size || o.req.Size == 0) && o.copy:
		out.Replies = fuseproto.AppendWrite(out.Replies, o.req.Unique, 0)
		m.done(o)
		return
	case o.req.Offset >= size || o.req.Size == 0 || m.plant.shortRead && o.req.Offset >= 16384 && o.req.Offset%8192 == 0:
		m.empty(o, out)
		return
	}
	n := uint32(min(uint64(o.req.Size), size-o.req.Offset))
	a, first, last := &m.node(ino).attr, o.req.Offset/core.ChunkSize, (o.req.Offset+uint64(n)-1)/core.ChunkSize
	hides := m.restored(ino) && !a.Holds(first, last) && !m.plant.unheldShown
	if hides && o.step != writeReread {
		m.fetch(o, ino, false, out)
		o.step = writeReread
		return
	}
	if !m.hold(o, fuseproto.OutHeaderSize+int(n), out) {
		return
	}
	clear(m.pool.Bytes(o.buf)[:fuseproto.OutHeaderSize+int(n)])
	o.req.Size = n
	o.step = writeChunk
	if !hides {
		m.chunks(o, ChunkCall{Read: true, Off: o.req.Offset, N: n}, out)
		return
	}
	sent := false
	for end := o.req.Offset + uint64(n); first <= last; first++ {
		if a.Holds(first, first) {
			off := max(o.req.Offset, first*core.ChunkSize)
			out.Chunks = append(out.Chunks, ChunkCall{Token: m.token(o, 0, waitChunk), File: m.file(ino), Read: true, Off: off, N: uint32(min(end, (first+1)*core.ChunkSize) - off)})
			sent = true
		}
	}
	if !sent {
		m.read(o, out)
	}
}

// behindWrite reports a WRITE of o's bytes in hand that the kernel sent before o.
func (m *Machine) behindWrite(o *op) bool {
	for _, p := range m.ops {
		if p == o {
			return false
		}
		if p.req.Opcode == fuseproto.OpWrite && p.req.NodeID == o.req.NodeID &&
			p.req.Offset < o.req.Offset+uint64(o.req.Size) && o.req.Offset < p.req.Offset+uint64(p.req.Size) {
			return true
		}
	}
	return false
}

// wroteFile runs the READs of ino that waited for a WRITE no longer in hand.
func (m *Machine) wroteFile(ino uint64, out *Output) {
	for i := 0; i < len(m.behind); {
		o := m.behind[i]
		if o.req.NodeID != ino || m.behindWrite(o) {
			i++
			continue
		}
		m.behind = slices.Delete(m.behind, i, i+1)
		m.read(o, out)
	}
}

// Leased takes the session lease running again after it lapsed: attributes fetched before are
// fetched again, a READ of an open file's too, as another node's close may have changed them, and
// the READs parked meanwhile run again, failing EIO those on a handle of a session the mount has
// left.
func (m *Machine) Leased(ctx *core.Context, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	m.seq++
	m.ran = m.seq
	for _, ino := range m.held {
		m.node(ino).refetch = true
	}
	ps := m.parked
	for _, o := range ps {
		if m.fenced(&o.req) {
			m.fail(o, EIO, out)
			continue
		}
		m.run(o, out)
	}
	m.parked = ps[:0]
}

// hold gives o a pool buffer of n bytes, answering EIO when the pool has none: in place, a READ's
// reply behind the header's headroom, which the chunk data is copied into once, and a WRITE's
// data while it waits for its raise of alloc_end.
func (m *Machine) hold(o *op, n int, out *Output) bool {
	b, err := m.pool.Alloc(n)
	if err != nil {
		m.failFor(o, causeMemory, EIO, out)
		return false
	}
	o.buf = b
	return true
}

// ChunkDone takes a chunk-client completion, freeing its buffer.
func (m *Machine) ChunkDone(ctx *core.Context, c *chunkstore.Completion, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[c.Token]
	if c.Buf != core.NoBuf {
		defer ctx.Pool.Free(c.Buf)
	}
	if !ok {
		return
	}
	o := w.o
	if o.req.Opcode == opBehind {
		delete(m.waits, c.Token)
		o.pending--
		n := m.node(o.req.NodeID)
		for i, w := range o.bufs {
			if w.at/core.ChunkSize == c.Off/core.ChunkSize {
				m.cfg.Grants.Flushed(m.cfg.Pool, w.charged)
				m.freeBuffer(w.buf)
				m.wbBytes -= w.size
				o.bufs = slices.Delete(o.bufs, i, i+1)
				break
			}
		}
		if len(n.full) > 0 {
			p := n.full[0]
			n.full = slices.Delete(n.full, 0, 1)
			m.buffered(p, n, out)
		}
		if len(o.bufs) == 0 {
			m.end(o, out)
		}
		return
	}
	if o.look.busy || o.clear.busy {
		delete(m.waits, c.Token)
		o.pending--
		if o.look.busy {
			m.peeked(o, c, out)
		} else {
			m.clearDone(o, c, out)
		}
		return
	}
	if o.writing && uint32(c.Off/core.ChunkSize) == o.chunk {
		o.chunk++
	}
	if o.pending--; o.pending == 0 {
		delete(m.waits, c.Token)
		o.writing = false
	}
	switch {
	case o.flush:
		if c.Status != chunkstore.StatusOK {
			o.flushErr = max(o.flushErr, errnoOf(c.Status))
		}
	case c.Status == chunkstore.StatusOK && o.req.Opcode == fuseproto.OpRead && c.Buf != core.NoBuf:
		b := ctx.Pool.Bytes(c.Buf)[c.Off%core.BlockSize:]
		reply := m.pool.Bytes(o.buf)[:fuseproto.OutHeaderSize+int(o.req.Size)]
		copy(reply[fuseproto.OutHeaderSize+int(c.Off-o.req.Offset):], b[:min(len(b), int(c.Len))])
	case c.Status == chunkstore.StatusOK, c.Status == chunkstore.StatusNoSpace && (m.plant.refusedAcked || m.plant.refusedSyncAcked && o.req.Opcode == fuseproto.OpWrite && m.mustSync(o)):
	default:
		o.errno, o.cause = errnoOf(c.Status), causeOf(c.Status)
	}
	if o.pending > 0 {
		return
	}
	if o.flush {
		m.flushDone(o, m.node(m.dataIno(o)), out)
		m.run(o, out)
		return
	}
	if o.req.Opcode == fuseproto.OpRead {
		m.read(o, out)
		return
	}
	ino := o.req.NodeID
	if o.req.Opcode != fuseproto.OpWrite {
		m.run(o, out)
		return
	}
	m.wrote(o, out)
	if n := m.nodes[ino]; n != nil && n.draining && n.busy.step == drainWrites {
		m.run(n.busy, out)
	}
}

// The steps of a drain.
const (
	drainWrites = iota + 1
	drainAnswer
)

// Drain takes an owner's ask that the mount drain a file: take the attributes of the
// file's pending purge, and answer once every chunk write it sent under older ones returned. It
// holds the file's attribute changes and new WRITEs meanwhile. An ask sent again before the drain
// read the attributes starts no other: it is answered with the word that the drain goes on, while
// a disk has yet to answer something the drain waits for, and with nothing otherwise.
func (m *Machine) Drain(ctx *core.Context, a *meta.DrainAsk, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	if slices.ContainsFunc(m.ops, func(p *op) bool {
		return p.req.Opcode == opDrain && p.ask == *a && p.step != drainAnswer
	}) {
		if chunk, ok := m.unlanded(a.Inode); ok && !m.plant.silentFlush {
			m.still(a, chunk, out)
		}
		return
	}
	o := m.newOp()
	o.req.Opcode, o.req.NodeID, o.ask = opDrain, a.Inode, *a
	m.run(o, out)
}

// unlanded is a chunk that a disk has yet to answer for something a drain of ino waits for: a
// flush, a punch, a look at a gap or a clear of the request holding the file, or, once the drain holds it, a
// WRITE sent before. While another request holds the file no WRITE counts: the drain waits for that
// request, which may be lost, and WRITEs sent past it land and follow each other for ever.
func (m *Machine) unlanded(ino uint64) (uint32, bool) {
	n := m.nodes[ino]
	if n == nil || n.busy == nil {
		return 0, false
	}
	for _, a := range [...]*askedChunks{&n.busy.look.askedChunks, &n.busy.clear.askedChunks} {
		if a.outs > 0 {
			return a.out[0], true
		}
	}
	if n.busy.writing {
		return n.busy.chunk, true
	}
	if n.draining || m.plant.wordWedged {
		for _, p := range m.ops {
			if p.writing && p.req.NodeID == ino && p.req.Opcode == fuseproto.OpWrite {
				return p.chunk, true
			}
		}
	}
	return 0, false
}

// still answers ask a with the word that its drain waits for a disk to answer for chunk, so that
// the owner does not evict the mount as silent: a write or read waits as long as its placement
// group has too few disks up.
func (m *Machine) still(a *meta.DrainAsk, chunk uint32, out *Output) {
	o := m.newOp()
	o.req.Opcode = opStill
	m.get(o, 0, a.Inode, meta.InodeAttr, nil, out)
	rd := &out.Reads[len(out.Reads)-1]
	rd.Reg, rd.Session, rd.Mount, rd.Term = meta.RegDraining, m.cfg.Session, m.cfg.Mount, a.Term
	rd.Drain, rd.Chunk = a.ID, chunk
}

// drain moves a drain on: it waits for the file's attributes and its chunk writes in flight,
// answers with a RegDrained read of the attributes, and takes them. A truncate's drain cuts the bytes the
// node wrote past their size under attributes of an earlier ctime than the ask names, whatever the reply
// shows: every truncate that leaves an entry moves the ctime past all before it, and the reply may come,
// sent again, once the purge ran. The owner sends an ask again until it counts the answer, so one may
// come after the purge too, when the bytes past the size are writes acknowledged since, under the
// truncate's ctime or a later one, which it leaves. Beside a pending truncate the size read covers the node's writes that end
// inside it, all of them stored by now, so it claims no size for those either. A settle's drain cuts none: the answer names the end of them, its mark, which no write
// moves until the entry is gone. The mark leaves out the size the node holds, as a truncate that freed
// nothing may have lowered the stored one since. A size the kernel holds past theirs, the node's own or
// one another call lowered already, drops its attributes. The entry lets go of a cut claim before the answer, as the
// purge that answer lets run may end before the reply, and a successor's commit of the claim would bring back a size over
// what it zeroed.
func (m *Machine) drain(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	switch o.step {
	case 0:
		if !m.lock(o, n) {
			return
		}
		n.draining, o.step = true, drainWrites
		fallthrough
	case drainWrites:
		if !m.flush(o, n, out) {
			return
		}
		if slices.ContainsFunc(m.ops, func(p *op) bool {
			return p.req.Opcode == fuseproto.OpWrite && p.req.NodeID == ino && p.step == writeChunk
		}) {
			return
		}
		m.fetch(o, ino, false, out)
		rd := &out.Reads[len(out.Reads)-1]
		rd.Reg, rd.Session, rd.Mount, rd.Term = meta.RegDrained, m.cfg.Session, m.cfg.Mount, o.ask.Term
		rd.Drain, rd.Mark = o.ask.ID, n.written
		if m.plant.markHeld {
			rd.Mark = max(rd.Mark, n.attr.Size)
		}
		m.notedDrain(o, n)
		if o.ask.Cuts && n.wctime < o.ask.Ctime {
			m.keepTo(n, 0)
		}
		o.step = drainAnswer
	case drainAnswer:
		was := shown(n).Size
		if _, ok := m.took(o, ino); ok {
			m.change(n)
			p, err := meta.DecodePurge(o.got[3].v)
			pending := o.got[3].ok && (err != nil || !p.Settles || m.plant.settleCuts)
			cuts := o.ask.Cuts && (n.wctime < o.ask.Ctime || m.plant.lateAskCuts)
			if m.plant.replyCuts || m.plant.settleCuts {
				cuts = pending
			}
			switch {
			case m.plant.noCut:
			case cuts:
				m.claims(n, claim{})
			case pending:
				m.claims(n, n.claim.past(n.attr.Size))
			}
			m.keep(n)
			m.noted(o, trace.FileDrained, ino, n.attr.Size, pending)
			if shown(n).Size < max(was, n.size) {
				out.Replies = fuseproto.AppendInvalInode(out.Replies, ino, -1, 0)
			}
		} else {
			m.keep(n)
			m.note(o, trace.FileRefused, ino, uint64(trace.FileDrain))
		}
		n.draining = false
		m.end(o, out)
	}
}

// commit serves FLUSH and FSYNC: the node's writes since its last commit set its size and its
// mtime, the latest of its last write's time and the stored mtime plus 1 ns. One that leaves the
// size as it is moves only mtime, comparing the size alone (Touch), so nodes closing one file at
// once never undo each other's compare, nor another node's extension or raise. A size it extends
// commits only while no purge is pending, its Txn checking the entry absent, and waits for one a
// truncate the node took may have left, during which the truncate's drain cuts the writes sent
// before it; reading the attributes again, it reads the entry with them and waits only while it
// finds one. When it finds the file gone, as its owner frees one with no name once it fenced the session, the
// writes no commit carried are lost with it (commitLost). Left with no writes meanwhile, as by a fence, it commits nothing. One whose handle's
// session the mount left before it builds its Txn fails EIO, as the owner may have purged past its
// writes without that drain. One that a record of another Txn than its last answered commits again (foreign, recommit):
// writes acknowledged while that one was in flight need a later mtime, and
// the replayed result is not what its last would have set. An FDATASYNC commits the mtime as an FSYNC
// does, after the bytes landed: another node that cached the file finds them only by it, and the
// writer may never send another commit. The FLUSH of a handle opened read-only commits nothing, as its
// process wrote nothing through it: a reader's close waits for no writer's, whose commit may wait for a purge.
// Buffered bytes land before the attributes are read: a close that this read fails has returned, and another node may write
// over them from then on.
func (m *Machine) commit(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.nodes[ino]
	switch o.step {
	case writePurge:
		// A fenced handle polls on though step 0 would fail it too: its poll fails it EIO, even
		// once its node is forgotten (TestAFlushWhosePollIsAnsweredAfterItsFenceAndForgetFails).
		if (n != nil && n.wrote || m.fenced(&o.req)) && !m.purged(o, n) {
			m.purge(o, ino, true, out)
			return
		}
		o.step = 0
		m.commit(o, out)
	case 0:
		if n != nil {
			n.reached(m.handles[o.req.Fh])
		}
		if n == nil || (!n.wrote || m.plant.syncsNothing || m.readersFlush(&o.req)) && !m.fenced(&o.req) {
			m.empty(o, out)
			return
		}
		if !m.lock(o, n) {
			return
		}
		o.step = 2
		if n.lastWrite == 0 {
			n.lastWrite = o.now
		}
		if o.again || n.attr.Mode == 0 {
			if o.step = 0; !m.flush(o, n, out) {
				return
			}
			m.get(o, 0, ino, meta.InodeAttr, nil, out)
			o.fetch = m.seq
			m.purge(o, ino, false, out)
			o.step = 1
			return
		}
		fallthrough
	case 1, 2:
		fetched := o.step == 1
		if m.fenced(&o.req) {
			m.fail(o, EIO, out)
			return
		}
		if o.step == 1 {
			if _, ok := m.took(o, ino); !ok {
				m.note(o, trace.FileGone, ino, 0)
				if m.changed = true; n.wrote {
					m.commitLost(o, EIO, out)
				}
				m.empty(o, out)
				return
			}
			if !n.wrote {
				m.empty(o, out)
				return
			}
		}
		if o.step = 2; !m.flush(o, n, out) {
			return
		}
		a := n.attr
		if m.plant.datasyncUnstamped && n.written <= a.Size && !o.write && o.req.Opcode == fuseproto.OpFsync && o.req.OpFlags&fuseproto.FsyncFdatasync != 0 {
			m.empty(o, out)
			return
		}
		if n.written > a.Size && (fetched && !m.purged(o, n) || !fetched && m.unpurged(n)) {
			m.unlock(o, out)
			o.step = writePurge
			m.purge(o, ino, fetched, out)
			return
		}
		b := a
		b.Size = max(a.Size, n.written)
		if m.plant.sizeOwn {
			b.Size = n.written
		}
		b.Mtime = meta.Mtime(a.Mtime, n.lastWrite, n.kept())
		b.Ctime = max(a.Ctime, b.Mtime)
		o.attr, o.writes, o.step = b, n.writes, 3
		n.carries(b.Size)
		m.sent(o, trace.FileCommit, ino, b.Size, a.Size)
		if b.Size == a.Size {
			o.attr.Ctime = a.Ctime
			if m.plant.coveredKept {
				n.entry = Entry{Ino: ino}
			}
			m.build(o, m.alone(o, n, ino, &a, o.fs.Touch(ino, a.Size, meta.Mtime(0, n.lastWrite, n.kept()))), out)
			return
		}
		m.build(o, m.alone(o, n, ino, &a, m.extend(o, ino, &a, &b)), out)
	case -1:
		if o.foreign() {
			m.unanswered(o, trace.FileUnanswered)
			m.recommit(o, out)
			return
		}
		seen := o.alone && m.keeps(n)
		if m.stored(n, &o.attr); seen {
			n.seen = n.attr
		}
		m.committed(o, n)
		m.answered(o, trace.FileCommitted, o.attr.Size)
		m.empty(o, out)
	}
}

// alone has commit o of n, whose Txn err says was built from attributes a, fail its checks if another node changed the
// file since a, where reads keep the kernel's mtime (keeps): the commit's answer does not tell of such a change.
// A program's close compares nothing, so that nodes closing a file at once each commit with their first Txn.
func (m *Machine) alone(o *op, n *node, ino uint64, a *meta.Attr, err error) error {
	if o.alone = m.keeps(n) && (o.req.Opcode != fuseproto.OpFlush || ownCommit(o)); !o.alone || err != nil || m.plant.ownUnchecked {
		return err
	}
	return o.fs.Unmoved(ino, a)
}

// claims has n claim c alone, which the state a successor adopts tells of (Handle.Lost).
func (m *Machine) claims(n *node, c claim) {
	if n.claim != c {
		n.claim, m.changed = c, true
		m.keep(n)
	}
}

// sizeStored leaves n the claim it noted (carries) as the Txn that has just landed was built: a smaller size since is another
// node's cut of what that Txn stored. The mtime of those writes stays owed.
func (m *Machine) sizeStored(n *node) { m.claims(n, n.since) }

// committed ends n's claim on its writes once o's Txn, which counted o.writes of them, committed them
// all, or its claim on the size once one counted since still owes its mtime.
func (m *Machine) committed(o *op, n *node) {
	if (n.writes == o.writes || m.plant.answerClearsLater) && n.written <= o.attr.Size {
		n.wrote, n.claim, m.changed = false, claim{}, true
		m.keep(n)
	} else if !m.plant.commitKeepsClaim {
		m.sizeStored(n)
	}
}
