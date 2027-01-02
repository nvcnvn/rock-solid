package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// flights is the most chunks of a file on their way to the disks at once with no request waiting for them.
const flights = 2

// wbuf is a write-back buffer of a file: acknowledged bytes [base, hi) of one chunk, held in buf from file offset at, and
// the blocks counted against the grant for them. A file has up to flights+1: wb, which its next write joins, and sent, one for
// each flush in flight of the request that holds the file, the oldest first, until flushDone: the chunk client copies the bytes
// only when it takes the call, which it may refuse for want of pool until a later tick. Of one sent, [base, hi) is what no
// flush's answer covers, which a successor flushes.
type wbuf struct {
	buf          core.IOBuf
	size         int
	at, base, hi uint64
	charged      uint64
	// since is when its flush was sent.
	since core.Tick
}

// flying is the flushes of n in flight.
func (n *node) flying() int {
	k := 0
	for k < flights && n.sent[k].buf != core.NoBuf {
		k++
	}
	return k
}

// reach is the end of n's uncommitted writes but for those of flush i, which lost its bytes.
func (n *node) reach(i int) uint64 {
	end := max(n.landed, n.wb.hi)
	for j := range n.flying() {
		if j != i {
			end = max(end, n.sent[j].hi)
		}
	}
	return end
}

// holds reports bytes of n in a buffer, a flush in flight or not.
func (n *node) holds() bool { return n.wb.buf != core.NoBuf || n.flying() > 0 }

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
	if n.flying() > 0 {
		return uint32(n.sent[0].at / core.ChunkSize), true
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

// beside reports that o may buffer a write though another request holds n: one that only flushes chunks before o's.
func (m *Machine) beside(o *op, n *node) bool {
	return n.busy.req.Opcode == opBehind && len(n.queue) == 0 && !slices.ContainsFunc(n.sent[:n.flying()], func(w wbuf) bool { return w.at/core.ChunkSize == o.req.Offset/core.ChunkSize })
}

// blocks is the physical blocks a write of [a, b) touches.
func blocks(a, b uint64) uint64 {
	if b <= a {
		return 0
	}
	return (b+core.BlockSize-1)/core.BlockSize - a/core.BlockSize
}

// buffer takes o's write of data into its file's buffer and reports whether it did: only with no
// other request changing the file's attributes but one that flushes other chunks (beside), no drain, its handle's session live, alloc_end, any
// purge it waits for and any gap it looks at behind it, within one chunk and joining the bytes buffered there, within the
// mount's share of the loop's pool and under the node's space grant.
func (m *Machine) buffer(o *op, n *node, data []byte) bool {
	off, end := o.req.Offset, o.req.Offset+uint64(len(data))
	w := &n.wb
	if s := &n.sent[0]; m.plant.behindJoins && s.buf != core.NoBuf && off >= s.base && end <= s.hi {
		copy(m.buffers().Bytes(s.buf)[off-s.at:], data)
		o.wctime = n.attr.Ctime
		m.count(o, n)
		return true
	}
	if m.cfg.Grants == nil || n.busy != nil && n.busy != o && !m.beside(o, n) || n.draining || m.fenced(&o.req) || past(o, n) || extends(o, n) && (m.unpurged(n) || m.gap(o, n, o.req.NodeID, off)) ||
		off/core.ChunkSize != (end-1)/core.ChunkSize {
		return false
	}
	base, hi := off, end
	if w.base < w.hi {
		if off/core.ChunkSize != w.base/core.ChunkSize || off > w.hi || end < w.base {
			return false
		}
		base, hi = min(base, w.base), max(hi, w.hi)
	}
	if !m.room(n, base, hi) {
		return false
	}
	add := blocks(base, hi) - w.charged
	o.granting = true
	if !m.cfg.Grants.Buffer(m.cfg.Pool, add, m.tick) {
		if m.plant.refusedClears {
			m.unbuffer(n)
		} else if w.base == w.hi {
			m.unjoin(n)
		}
		return false
	}
	m.listFirst(o)
	if w.charged == 0 && n.flying() == 0 {
		n.landed = n.written
	}
	if !m.plant.entryFirst {
		copy(m.buffers().Bytes(w.buf)[off-w.at:], data)
	}
	if w.charged == 0 {
		m.changed = true
	}
	w.base, w.hi, w.charged = base, hi, w.charged+add
	o.wctime = n.attr.Ctime
	m.count(o, n)
	if m.plant.entryFirst {
		copy(m.buffers().Bytes(w.buf)[off-w.at:], data)
	}
	return true
}

// room makes n's buffer hold [base, hi), growing it by doubling within the chunk, and reports
// whether the mount's share of the pool and the pool had room. The buffer a larger one replaces is freed
// once the entry names that one.
func (m *Machine) room(n *node, base, hi uint64) bool {
	w, pool := &n.wb, m.buffers()
	at := base / core.BlockSize * core.BlockSize
	if w.buf != core.NoBuf && at >= w.at && hi <= w.at+uint64(w.size) {
		return true
	}
	if w.buf != core.NoBuf {
		at = min(at, w.at)
	}
	size := max(int(hi-at), 2*w.size)
	size = min((size+core.BlockSize-1)/core.BlockSize*core.BlockSize, int(core.ChunkSize-at%core.ChunkSize))
	if m.wbBytes-w.size+size > m.cfg.WriteBack {
		return false
	}
	b, err := pool.Alloc(size)
	if err != nil {
		return false
	}
	old := *w
	m.wbBytes += size - w.size
	w.buf, w.size, w.at = b, size, at
	if old.buf != core.NoBuf {
		copy(pool.Bytes(b)[w.base-at:], pool.Bytes(old.buf)[w.base-old.at:w.hi-old.at])
		m.keep(n)
		m.freeBuffer(old.buf)
	}
	return true
}

// count counts o's write as acknowledged, for the size the next commit sets, and has its entry hold it.
func (m *Machine) count(o *op, n *node) {
	was, owed := uncommitted(n), n.wrote && !n.heard
	end := o.req.Offset + uint64(o.req.Size)
	if o.step == writeChunk {
		n.landed = max(n.landed, end)
	}
	n.raised = min(n.raised, n.written)
	answered := !m.mustSync(o) || m.plant.syncOwed
	n.add(end, o.wctime, answered)
	n.since.add(end, o.wctime, answered)
	n.wrote, n.heard, n.lost, n.lastWrite, n.writes = true, false, false, max(n.lastWrite, o.now), n.writes+1
	m.wroteUnsynced(n, o.req.NodeID, o.req.Fh)
	m.changed = m.changed || !owed || !was && uncommitted(n)
	n.entry.Ino = o.req.NodeID
	m.keep(n)
	step := trace.FileWrote
	if o.step != writeChunk {
		step = trace.FileBuffered
	}
	m.wroteAt(o, step, o.req.Offset, o.req.Offset+uint64(o.req.Size))
}

// buffered answers a buffered WRITE. One that fills its chunk has it flushed with no request waiting (fly), so that the next
// chunk fills meanwhile. While that can't be, it waits at the head of the file's queue for a flush to land (flown), or for its own.
func (m *Machine) buffered(o *op, n *node, out *Output) {
	if n.full() {
		o.step = writeFull
		if free := n.busy == nil || n.busy == o; !(free || n.busy.req.Opcode == opBehind) || !m.fly(o.req.NodeID, n, out) {
			if !m.lock(o, n) {
				return
			}
			if !m.flush(o, n, out) {
				o.step = writeFlush
				return
			}
		}
	}
	o.step = writeLanded
	m.landed(o, n, out)
}

// full reports that n's buffer holds its chunk's last byte.
func (n *node) full() bool { return n.wb.base < n.wb.hi && n.wb.hi%core.ChunkSize == 0 }

// fly has n's buffer flushed with no request waiting, if the flushes in flight and the mount's share leave room for it, and
// reports whether they did.
func (m *Machine) fly(ino uint64, n *node, out *Output) bool {
	if n.flying() == flights || !m.spare() {
		return false
	}
	m.launch(ino, n, out)
	return true
}

// launch flushes n's buffer by a request of the mount's own that holds the file: the one that does so already, or a new one
// that takes the lock from the request that has it.
func (m *Machine) launch(ino uint64, n *node, out *Output) {
	b := n.busy
	if b == nil || b.req.Opcode != opBehind {
		b = m.newOp()
		b.req.Opcode, b.req.NodeID, n.busy = opBehind, ino, b
	}
	m.flush(b, n, out)
	b.since = n.sent[0].since
}

// flown takes the answer of one chunk o, an opBehind, flushed. A WRITE that waited for it to have its own chunk flushed goes
// on, before whatever waits behind it for the file, and o ends with its last flush.
func (m *Machine) flown(o *op, c *chunkstore.Completion, out *Output) {
	ino, e := o.req.NodeID, fuseproto.Errno(0)
	if c.Status != chunkstore.StatusOK {
		e = errnoOf(c.Status)
	}
	n := m.node(ino)
	m.flushDone(o, n, slices.IndexFunc(n.sent[:n.flying()], func(w wbuf) bool { return w.at/core.ChunkSize == c.Off/core.ChunkSize }), e, out)
	if len(n.queue) > 0 && n.queue[0].step == writeFull && m.fly(ino, n, out) {
		p := n.queue[0]
		n.queue = n.queue[:copy(n.queue, n.queue[1:])]
		p.step = writeLanded
		m.landed(p, n, out)
	}
	if o.pending == 0 {
		m.run(o, out)
	}
}

// spare reports whether the mount's share has room for one chunk more beside a whole one for each buffer, so that no
// file's buffer fails to grow for a chunk another waits no longer for, and of many writers each has a chunk in flight before one has two.
// ponytail: a file's small buffer counts as a whole chunk; count what each may still grow by if that keeps writers waiting.
func (m *Machine) spare() bool {
	need := core.ChunkSize
	for _, ino := range m.held {
		n := m.nodes[ino]
		if need += n.flying() * core.ChunkSize; n.wb.buf != core.NoBuf {
			need += core.ChunkSize
		}
	}
	return need <= m.cfg.WriteBack
}

// flush sends n's buffered bytes as a chunk write marked granted, which o, holding n, waits for,
// and reports whether nothing was left to send. A flush in flight is not sent again.
func (m *Machine) flush(o *op, n *node, out *Output) bool {
	w := n.wb
	if w.buf == core.NoBuf || m.plant.flushSkipped {
		return true
	}
	s := &n.sent[n.flying()]
	*s, n.wb, o.flush = w, wbuf{}, true
	s.since = m.tick
	m.chunks(o, ChunkCall{Off: w.base, Data: m.buffers().Bytes(w.buf)[w.base-w.at : w.hi-w.at], Granted: true}, out)
	if m.plant.clearedAtSend {
		s.base = w.hi
		m.keep(n)
	}
	return false
}

// flushDone takes flush i of n, o's, completed with e: its blocks flushed, its buffer freed, and a failure told to
// the file's handles, or counted with none left that could write. The size the next commit sets then covers only what
// landed or still may, so that no node reads zeros where the lost bytes were. A node that owes nothing lost its writes at a
// fence, which told or counted them. The entry lets go of the flushed bytes here, before o goes on to whatever
// waited for them, and of lost ones only once the state tells of the loss.
func (m *Machine) flushDone(o *op, n *node, i int, e fuseproto.Errno, out *Output) {
	w := n.sent[i]
	m.cfg.Grants.Flushed(m.cfg.Pool, w.charged)
	m.changed = true
	if e == 0 {
		n.landed = max(n.landed, w.hi)
	} else {
		n.lost = true
		if n.wrote {
			m.unheard(m.dataIno(o), e)
			lower(n, m.dataIno(o), n.reach(i), out)
		}
	}
	if e != 0 {
		m.tellLoss(o, e)
		if !m.plant.clearedUntold {
			m.tellNow()
		}
		if o.syncs {
			o.errno = e
		}
	}
	copy(n.sent[i:], n.sent[i+1:])
	n.sent[flights-1] = wbuf{}
	if o.req.Opcode == opBehind && n.flying() > 0 {
		o.since = n.sent[0].since
	}
	if m.plant.behindCleared {
		m.unbuffer(n)
	}
	m.keep(n)
	m.freeBuffer(w.buf)
	m.wbBytes -= w.size
	m.note(o, trace.FileFlushed, m.dataIno(o), 0)
}

// tellLoss sets loss e on every handle of the session open on o's file, reported once to each at
// its next FLUSH or FSYNC, those in hand first, as one that waited for the flush took its handle's
// report before the failure. A commit of the mount's own, a release's, takes no report: it has no
// process to hand it to.
func (m *Machine) tellLoss(o *op, e fuseproto.Errno) {
	m.lose(m.dataIno(o), e)
	for _, fh := range m.files {
		if h := m.handles[fh]; (h.ino == m.dataIno(o) || m.plant.lossToAll) && h.session == m.cfg.Session && (!m.plant.lossToOwnOnly || fh == o.req.Fh) {
			h.lost, h.gone, m.changed = e, false, true
			if n := m.nodes[h.ino]; n != nil {
				n.lossy = true
			}
		}
	}
	for _, p := range m.ops {
		if h := m.handles[p.req.Fh]; h != nil && h.lost != 0 && p.req.Unique != 0 && p.req.NodeID == m.dataIno(o) && (p.req.Opcode == fuseproto.OpFlush || p.req.Opcode == fuseproto.OpFsync) {
			if p.write {
				p.lost = max(p.lost, m.lostToWrite(&p.req))
			} else {
				p.lost = max(p.lost, m.lost(&p.req))
			}
		}
	}
}

// through counts o's WRITE, sent through, in the grant's ask unless it asked to be buffered or never is.
func (m *Machine) through(o *op) {
	if m.cfg.Grants != nil && !o.granting && !m.mustSync(o) {
		m.cfg.Grants.Wrote(m.cfg.Pool, blocks(o.req.Offset, o.req.Offset+uint64(o.req.Size)), m.tick)
	}
}

// unbuffer drops n's buffers. Those of flushes in flight stay until flushDone; the entry lets go of all here.
func (m *Machine) unbuffer(n *node) {
	for i := range n.sent {
		n.sent[i].base = n.sent[i].hi
	}
	m.unjoin(n)
}

// unjoin drops the buffer n's next write would join, its bytes counted flushed.
func (m *Machine) unjoin(n *node) {
	w := n.wb
	n.wb = wbuf{}
	m.keep(n)
	if w.buf != core.NoBuf {
		m.cfg.Grants.Flushed(m.cfg.Pool, w.charged)
		m.freeBuffer(w.buf)
		m.wbBytes -= w.size
	}
}

// overlay is the plant readFromBuffer: it lays the bytes the file's buffer or its flushes in flight hold over
// what the chunks answered READ o.
func (m *Machine) overlay(o *op) {
	n, at := m.node(o.req.NodeID), o.req.Offset
	for _, w := range append(n.sent[:], n.wb) {
		if lo, hi := max(at, w.base), min(at+uint64(o.req.Size), w.hi); w.buf != core.NoBuf && lo < hi {
			copy(m.pool.Bytes(o.buf)[fuseproto.OutHeaderSize+int(lo-at):], m.buffers().Bytes(w.buf)[lo-w.at:hi-w.at])
		}
	}
}
