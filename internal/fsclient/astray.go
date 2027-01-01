package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// mendWait is an attribute request's wait token, and the token of the Drop it waits for, which another asked for.
type mendWait struct{ drop, token uint64 }

// mends has o, a GETATTR or STATX, wait until the kernel dropped the page an append went astray in, and reports whether it does
// (docs/design/lock-page-drop.md, "An append the daemon moved"). The kernel discards the answer, its attributes dropped
// since it asked, so the drop also brings its size up to the stored one.
func (m *Machine) mends(o *op, out *Output) bool {
	n := m.nodes[o.req.NodeID]
	if n == nil || !n.astray && n.mending == 0 || m.plant.straysKept || m.plant.straysAnswered && n.mending != 0 {
		return false
	}
	token := m.token(o, -1, waitDrop)
	if n.mending != 0 {
		m.mendWaits = append(m.mendWaits, mendWait{n.mending, token})
		return true
	}
	d := Drop{Token: token, Ino: o.req.NodeID}
	if size := shown(n).Size; size > n.reach && !m.plant.straysShort {
		d.Size = size
	}
	n.astray, n.mending, n.dropped = false, token, true
	out.Drops = append(out.Drops, d)
	return true
}

// mended has the requests that wait for the Drop of token, asked for ino, go on.
func (m *Machine) mended(ino, token uint64, out *Output) {
	if n := m.nodes[ino]; n != nil && n.mending == token {
		n.mending = 0
	}
	for {
		i := slices.IndexFunc(m.mendWaits, func(w mendWait) bool { return w.drop == token })
		if i < 0 {
			return
		}
		t := m.mendWaits[i].token
		m.mendWaits = slices.Delete(m.mendWaits, i, i+1)
		o := m.waits[t].o
		delete(m.waits, t)
		o.pending--
		m.run(o, out)
	}
}

// strays notes that the kernel put the O_APPEND WRITE o in its page elsewhere than the mount places it.
func (n *node) strays(o *op) {
	if o.req.Offset == o.from {
		return
	}
	if !n.astray {
		n.astray, n.reach = true, 0
	}
	n.reach = max(n.reach, o.from)
}

// grew notes that the kernel's size reaches the end of the WRITE o once it has the answer, as it puts it.
func (n *node) grew(o *op) {
	at := o.req.Offset
	if o.placed {
		at = o.from
	}
	n.reach = max(n.reach, at+uint64(o.req.Size))
}

// untrusted reports that no answer may have the kernel trust n's attributes yet, as a read would take its page without asking.
func (m *Machine) untrusted(n *node) bool {
	return (n.astray || n.mending != 0) && !m.plant.straysTimed
}

// AppendDrop appends d's notifications, each a FUSE frame, which go to the kernel in order, each in a write of its own.
func (d Drop) AppendDrop(dst []byte) []byte {
	if d.Size > 0 {
		dst = fuseproto.AppendStore(dst, d.Ino, d.Size-1, []byte{0})
	}
	return fuseproto.AppendInvalInode(dst, d.Ino, 0, 0)
}
