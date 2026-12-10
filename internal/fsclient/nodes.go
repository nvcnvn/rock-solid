package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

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
