package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// The steps of a RELEASE.
const (
	releaseLeft = iota + 1
	releaseCommits
	releaseCommitted
)

// openWrites are the access modes of an open file that writes, O_WRONLY and O_RDWR.
const openWrites = 3

// openDsync is O_DSYNC, which O_SYNC includes.
const openDsync = 0x1000

// release ends a handle; the last of a file's on the mount under its session deregisters the
// mount's open at the file's owner before its reply, holding the inode so no open overtakes it.
// The writes no flush committed are committed before that, by a commit of the mount's own: the
// kernel writes a mapping's pages back after the FLUSH of the close that left them, and closes a
// file of an io_uring's own table with no FLUSH. The kernel has its reply before that commit, which
// may wait for a purge or an owner as long as either takes: nobody waits for a RELEASE's reply, but
// each holds one of the kernel's maxBackground requests, which every file's buffered WRITEs share.
// The handle is unheld from then on, so a successor commits and releases it, as the kernel sends
// no RELEASE again. A handle that could write commits them though
// others stay open, once, as another may go on writing: the next open on another node is to see
// what its process wrote. A commit that fails ends the claim (commitLost): the owner drains only
// mounts that have the file open, so one after the deregistration could claim bytes a truncate's
// purge zeroed meanwhile. A handle of a session the mount has left deregisters nothing: the owner
// closes its open once that session's fence is acknowledged. A handle released with a loss no FLUSH
// or FSYNC took told nobody of it, so the mount counts it.
func (m *Machine) release(o *op, out *Output) {
	h := m.handles[o.req.Fh]
	if o.step == releaseLeft || h == nil {
		m.changed = m.changed || o.step == releaseLeft
		m.empty(o, out)
		return
	}
	if h.unheld && o.req.Unique != 0 {
		m.empty(o, out)
		return
	}
	if o.step == releaseCommits {
		if m.committing(h.ino) {
			return
		}
		o.step = releaseCommitted
	}
	n := m.nodes[h.ino]
	file := n != nil && o.req.Opcode == fuseproto.OpRelease && h.session == m.cfg.Session
	last := file && m.opens(n) == 1
	if h.lost != 0 && !h.counted && o.step == 0 && file && !h.readOnly {
		was := h.unheld
		h.counted, h.unheld = true, true
		m.unheard(h.ino, h.lost)
		h.unheld = was
	}
	owes := file && n.wrote && !m.plant.releaseDropsWrites && !m.plant.closedUnsettled
	if owes && (o.step == 0 && (last || o.req.Flags&openWrites != 0) || last && o.writes != n.writes) {
		o.step, o.writes = releaseCommits, n.writes
		if o.req.Unique != 0 && !m.plant.releaseWaits {
			out.Replies = fuseproto.AppendEmpty(out.Replies, o.req.Unique)
			o.req.Unique, h.unheld, m.changed = 0, true, true
		}
		m.ownRequest(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: h.ino, Fh: o.req.Fh}, o.now, out)
		return
	}
	if last && !m.plant.closedUnsettled && (!m.lock(o, n) || !m.flush(o, n, out)) {
		return
	}
	if file && h.file && !h.released {
		m.note(o, trace.FileReleased, h.ino, 0)
	}
	delete(m.handles, o.req.Fh)
	m.freeFh = append(m.freeFh, h)
	if h.file {
		m.unfile(o.req.Fh)
	}
	if n != nil && o.req.Opcode == fuseproto.OpRelease {
		defer m.drop(h.ino, n)
	}
	if !file {
		m.empty(o, out)
		return
	}
	n.opens--
	if n.opens == 0 {
		i := slices.Index(m.held, h.ino)
		m.held[i] = m.held[len(m.held)-1]
		m.held = m.held[:len(m.held)-1]
	}
	if !last {
		m.empty(o, out)
		return
	}
	lower(n, h.ino, 0, out)
	n.wrote, m.changed = false, true
	m.keep(n)
	m.get(o, 0, h.ino, meta.InodeAttr, nil, out)
	m.reg(meta.RegRelease, h.session, out)
	o.step = releaseLeft
}

// committedFile runs the RELEASEs of ino that waited for a commit of the mount's own.
func (m *Machine) committedFile(ino uint64, out *Output) {
	for _, o := range slices.Clone(m.ops) {
		if o.req.Opcode == fuseproto.OpRelease && o.req.NodeID == ino && o.step == releaseCommits {
			m.run(o, out)
		}
	}
}
