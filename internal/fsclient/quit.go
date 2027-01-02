package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Gone takes the end of the mount's connection: the kernel dropped each RELEASE it had not sent yet,
// as an unmount does, though the WRITEs before them came. So the mount releases every handle still
// open itself, which commits what the files are owed, and lets every lock go.
func (g *Mount) Gone(ctx *core.Context, out *MountOutput) {
	g.out, g.gone = out, true
	g.releaseGone(ctx)
}

// releaseGone releases the handles of an ended connection once no request of it is held back.
func (g *Mount) releaseGone(ctx *core.Context) {
	if g.gone && g.m != nil && len(g.waiting) == 0 {
		g.feed(ctx, g.m.connectionGone)
	}
}

// Quit starts a commit of each open file's writes acknowledged so far, at wall-clock time now, before
// the daemon stops (Owing). A write answered after it is stored and committed first (mustSync), as a successor of
// another layout of the kept area takes no buffer.
func (g *Mount) Quit(ctx *core.Context, now int64, out *MountOutput) {
	g.out = out
	if g.m != nil {
		g.feed(ctx, func(o *Output) { g.m.quit(now, o) })
	}
}

// Owing appends to dst the files whose commits Quit started are in flight and, once the connection
// is gone, each file with an uncommitted write, a WRITE in hand or, before the mount's first session,
// a write its predecessor left uncommitted.
func (g *Mount) Owing(dst []uint64) []uint64 {
	if g.gone {
		for i := range g.waiting {
			if fuseproto.Decode(g.waiting[i].frame, &g.rq) == nil && g.rq.Opcode == fuseproto.OpWrite {
				dst = owe(dst, g.rq.NodeID)
			}
		}
		if g.m == nil {
			for _, a := range g.adopted {
				if (a.Lost || a.Wrote) && !a.Fenced {
					dst = owe(dst, a.Ino)
				}
			}
		} else {
			dst = g.m.owed(dst)
		}
	}
	if g.m == nil {
		return dst
	}
	return g.m.owing(dst)
}

func owe(dst []uint64, ino uint64) []uint64 {
	if slices.Contains(dst, ino) {
		return dst
	}
	return append(dst, ino)
}

func (m *Machine) connectionGone(out *Output) {
	if m.gone = !m.plant.goneKeeps; !m.gone {
		return
	}
	for _, o := range slices.Clone(m.ops) {
		if o.req.Opcode == fuseproto.OpSetlkw {
			m.interrupt(o.req.Unique, out)
		}
	}
	m.releaseGone(out)
}

// releaseGone releases each handle of a gone connection whose file no request of the kernel's in
// hand names, as a WRITE's bytes are to land before the commit, and lets go of the file's locks.
func (m *Machine) releaseGone(out *Output) {
	busy := map[uint64]bool{}
	for _, o := range m.ops {
		if o.req.Unique != 0 {
			busy[o.req.NodeID], busy[o.req.OutNodeID], busy[o.child] = true, true, true
		}
	}
	for _, fl := range slices.Clone(m.locks) {
		for _, w := range slices.Clone(fl.owners) {
			if !busy[fl.ino] && !slices.ContainsFunc(m.ops, func(o *op) bool { return !o.ended && unlocking(o, fl, w.id) }) {
				m.unlockOwner(fl.ino, w.id, fl.kind, out)
			}
		}
	}
	for _, fh := range slices.Clone(m.files) {
		if h := m.handles[fh]; h != nil && h.session == m.cfg.Session && !h.unheld && !busy[h.ino] {
			m.unheld(fh, out)
		}
	}
}

func (m *Machine) quit(now int64, out *Output) {
	m.stopping = !m.plant.stopBuffers
	started := map[uint64]bool{}
	for _, fh := range slices.Clone(m.files) {
		h := m.handles[fh]
		if h == nil || h.session != m.cfg.Session || started[h.ino] {
			continue
		}
		if n := m.nodes[h.ino]; n != nil && n.wrote {
			started[h.ino] = true
			o := m.newOp()
			o.req, o.now, o.quits = fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: h.ino, Fh: fh}, now, true
			o.fs.Volume, o.fs.Req = m.cfg.Volume, nil
			m.run(o, out)
		}
	}
}

func (m *Machine) owing(dst []uint64) []uint64 {
	for _, o := range m.ops {
		if o.quits {
			dst = owe(dst, o.req.NodeID)
		}
	}
	if m.gone {
		dst = m.owed(dst)
	}
	return dst
}

// owed appends to dst the files with an uncommitted write or one of the kernel's WRITEs in hand, whose
// bytes land after the end of the connection too.
func (m *Machine) owed(dst []uint64) []uint64 {
	for _, o := range m.ops {
		if o.req.Unique != 0 && o.req.Opcode == fuseproto.OpWrite {
			dst = owe(dst, o.req.NodeID)
		}
	}
	for _, ino := range m.held {
		if n := m.nodes[ino]; n != nil && n.wrote {
			dst = owe(dst, ino)
		}
	}
	return dst
}
