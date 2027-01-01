package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// wbuf is a file's write-back buffer: the acknowledged bytes [base, hi) of one chunk no flush has
// sent yet, held in buf from file offset at, and the blocks counted against the grant for them.
// One a flush in flight sent stays until the flush completes, empty (base == hi): the chunk
// client copies the bytes only when it takes the call, which it may refuse for want of pool until
// a later tick. The flush's request holds the file until then, so no write joins the buffer or
// grows it, and unbuffer, the one other place that frees it, leaves it to flushDone. landed is the end
// of the file's uncommitted writes that are on the chunks, not in the buffer. kept is where the bytes start
// that no flush's answer covers, base until one is sent, which a successor flushes.
type wbuf struct {
	buf          core.IOBuf
	size         int
	at, base, hi uint64
	charged      uint64
	landed       uint64
	kept         uint64
}

// blocks is the physical blocks a write of [a, b) touches.
func blocks(a, b uint64) uint64 {
	if b <= a {
		return 0
	}
	return (b+core.BlockSize-1)/core.BlockSize - a/core.BlockSize
}

// buffer takes o's write of data into its file's buffer and reports whether it did: only with no
// other request changing the file's attributes, no drain, its handle's session live, alloc_end, any
// purge it waits for and any gap it looks at behind it, within one chunk and joining the bytes buffered there, within the
// mount's share of the loop's pool and under the node's space grant.
func (m *Machine) buffer(o *op, n *node, data []byte) bool {
	behind := n.busy != nil && n.busy.req.Opcode == opBehind && len(n.queue) == 0 && len(n.full) == 0
	off, end := o.req.Offset, o.req.Offset+uint64(len(data))
	w := &n.wb
	if m.cfg.Grants == nil || n.busy != nil && n.busy != o && !behind || n.draining || m.fenced(&o.req) || past(o, n) || extends(o, n) && (m.unpurged(n) || m.gap(o, n, o.req.NodeID, off)) ||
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
		if w.base == w.hi {
			m.unbuffer(n)
		}
		return false
	}
	m.listFirst(o)
	if !m.plant.entryFirst {
		copy(m.buffers().Bytes(w.buf)[off-w.at:], data)
	}
	if w.charged == 0 {
		w.landed, m.changed = n.written, true
	}
	w.base, w.kept, w.hi, w.charged = base, base, hi, w.charged+add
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
		n.wb.landed = max(n.wb.landed, end)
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

// buffered answers a buffered WRITE, once a write that fills its chunk flushed it.
func (m *Machine) buffered(o *op, n *node, out *Output) {
	if Behind > 0 && n.wb.hi%core.ChunkSize == 0 && n.wb.base < n.wb.hi {
		b := n.busy
		if b == nil || b == o {
			if b == o {
				n.busy = nil
			}
			b = m.newOp()
			b.req.Opcode, b.req.NodeID = opBehind, o.req.NodeID
			n.busy = b
		}
		if len(b.bufs) >= Behind {
			n.full = append(n.full, o)
			return
		}
		w := n.wb
		n.wb = wbuf{}
		m.chunks(b, ChunkCall{Off: w.base, Data: m.buffers().Bytes(w.buf)[w.base-w.at : w.hi-w.at], Granted: true}, out)
		b.bufs = append(b.bufs, w)
		o.step = writeLanded
		m.landed(o, n, out)
		return
	}
	if n.wb.hi%core.ChunkSize == 0 && m.lock(o, n) && !m.flush(o, n, out) {
		o.step = writeFlush
		return
	}
	o.step = writeLanded
	m.landed(o, n, out)
}

// flush sends n's buffered bytes as a chunk write marked granted, which o, holding n, waits for,
// and reports whether nothing was left to send. A flush in flight is not sent again.
func (m *Machine) flush(o *op, n *node, out *Output) bool {
	w := &n.wb
	if w.base == w.hi || m.plant.flushSkipped {
		return true
	}
	m.chunks(o, ChunkCall{Off: w.base, Data: m.buffers().Bytes(w.buf)[w.base-w.at : w.hi-w.at], Granted: true}, out)
	o.flush, o.flushed = true, w.charged
	w.base, w.charged = w.hi, 0
	if m.plant.clearedAtSend {
		w.kept = w.hi
		m.keep(n)
	}
	return false
}

// flushDone takes o's flush completed: its blocks flushed, its buffer freed, and a failure told to
// the file's handles. With none left that could write, a failure is counted instead, and the size the
// next commit sets covers only the writes that landed. A node that owes nothing lost its writes at a
// fence, which told or counted them. The entry lets go of the flushed bytes here, before o goes on to whatever
// waited for them, and of lost ones only once the state tells of the loss.
func (m *Machine) flushDone(o *op, n *node, out *Output) {
	m.cfg.Grants.Flushed(m.cfg.Pool, o.flushed)
	e, landed := o.flushErr, n.wb.landed
	o.flush, o.flushed, o.flushErr, m.changed = false, 0, 0, true
	if e != 0 {
		n.lost = true
		if n.wrote && m.unheard(m.dataIno(o), e) {
			lower(n, m.dataIno(o), landed, out)
		}
		m.tellLoss(o, e)
		if !m.plant.clearedUntold {
			m.tellNow()
		}
		if o.syncs {
			o.errno = e
		}
	}
	m.unbuffer(n)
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

// unbuffer drops n's buffer, its bytes counted flushed, unless a flush in flight sends it: that has
// every byte, and flushDone drops it. The entry lets go of the bytes first in both cases.
func (m *Machine) unbuffer(n *node) {
	w := n.wb
	if w.buf == core.NoBuf || n.busy != nil && n.busy.flush {
		n.wb.kept = w.hi
		m.keep(n)
		return
	}
	n.wb = wbuf{}
	m.keep(n)
	m.cfg.Grants.Flushed(m.cfg.Pool, w.charged)
	m.freeBuffer(w.buf)
	m.wbBytes -= w.size
}

// overlay is the plant readFromBuffer: it lays the bytes the file's buffer or its flush in flight holds over
// what the chunks answered READ o.
func (m *Machine) overlay(o *op) {
	w, at := &m.node(o.req.NodeID).wb, o.req.Offset
	if lo, hi := max(at, w.kept), min(at+uint64(o.req.Size), w.hi); w.buf != core.NoBuf && lo < hi {
		copy(m.pool.Bytes(o.buf)[fuseproto.OutHeaderSize+int(lo-at):], m.buffers().Bytes(w.buf)[lo-w.at:hi-w.at])
	}
}
