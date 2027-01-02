package sim

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Drop is a write of an inval_inode of every page of node ino by a thread of its own: the attributes go
// stale at once, and done runs when each page locked now is unlocked and dropped, at once for a node
// the kernel does not hold.
func (m *Mount) Drop(frame []byte, done func()) error {
	_, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		return err
	}
	ino, off, n, err := fuseproto.DecodeInvalInode(body)
	if err != nil || off != 0 || n > 0 {
		return errors.Join(errUnhandled, err)
	}
	in := m.inodes[ino]
	if in == nil {
		done()
		return nil
	}
	m.attrVersion++
	in.attrVersion = m.attrVersion
	in.stale = true
	var held []*page
	for _, pg := range in.pages {
		if pg != nil && pg.locked {
			held = append(held, pg)
		}
	}
	in.invalidate(0, -1)
	var wait func()
	wait = func() {
		if slices.ContainsFunc(held, func(pg *page) bool { return pg.locked }) {
			m.block(wait)
			return
		}
		done()
	}
	wait()
	return nil
}

// Size is the size the kernel holds of node ino, 0 if it holds no node.
func (m *Mount) Size(ino uint64) uint64 {
	if in := m.inodes[ino]; in != nil {
		return in.size
	}
	return 0
}

// sizeWait is how long a grant's requests for the attributes go on (sizeWait in internal/frontend/fuse).
const sizeWait = core.Tick(10_000_000)

// Grant is a Drop after which its thread asks for the node's attributes, as a statx with AT_STATX_FORCE_SYNC does, until the
// kernel's size is the one answered. done tells whether it came to be.
func (m *Mount) Grant(frame []byte, done func(sized bool)) error {
	return m.Drop(frame, func() {
		_, body, _ := fuseproto.DecodeReply(frame)
		ino, _, _, _ := fuseproto.DecodeInvalInode(body)
		if in := m.inodes[ino]; in != nil {
			m.ask(in, m.now()+sizeWait, &fuseproto.SizeTaken{}, done)
			return
		}
		done(false)
	})
}

func (m *Mount) ask(in *inode, until core.Tick, taken *fuseproto.SizeTaken, done func(sized bool)) {
	p, before, version := &Process{m: m}, in.size, m.attrVersion
	m.send(&fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: in.id, GID: 0x52534744}, func(errno int32, body []byte) error {
		if errno != 0 {
			done(false)
			return nil
		}
		valid, nsec, a, err := fuseproto.DecodeAttrOut(body)
		if err != nil {
			return err
		}
		then := func() {
			switch {
			case taken.Answered(before, a.Size, in.size) || m.AskOnce:
				done(true)
			case m.now() >= until:
				done(false)
			default:
				m.ask(in, until, taken, done)
			}
		}
		if p.storeAttributes(in, &a, m.expiry(valid, nsec), version) {
			m.dropLate(in, then)
			return nil
		}
		then()
		return nil
	})
}

// Raise is a store notification of one byte by a thread of its own: it raises the size to the byte's end and puts the byte in the page, if
// the kernel holds that, once it is unlocked (fuse_notify_store, dev.c). done then runs.
func (m *Mount) Raise(frame []byte, done func()) error {
	_, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		return err
	}
	ino, off, data, err := fuseproto.DecodeStore(body)
	if err != nil || len(data) != 1 {
		return errors.Join(errUnhandled, err)
	}
	in := m.inodes[ino]
	if in == nil {
		done()
		return nil
	}
	if in.size < off+1 {
		m.attrVersion++
		in.attrVersion, in.size = m.attrVersion, off+1
	}
	var put func()
	put = func() {
		if i := int(off / PageSize); i < len(in.pages) && in.pages[i] != nil {
			if in.pages[i].locked {
				m.block(put)
				return
			}
			in.pages[i].data[off%PageSize] = data[0]
		}
		done()
	}
	put()
	return nil
}

// lateDrop is a page drop a thread has yet to make, from until on, and go on.
type lateDrop struct {
	until core.Tick
	f     func()
}

// maxLag bounds how long a page drop waits with Lag: the reader and an opener's two round trips fit in it.
const maxLag = core.Tick(20_000)

// Lag has a quarter of the page drops that leave a gap wait up to maxLag for their thread, drawn from rng, as one the
// kernel preempts does, rather than to the daemon's next Read; the daemon reads again at LagEnd.
func (m *Mount) Lag(rng *core.Rand) { m.lag = rng }

// LagEnd is how long from now the first page drop still waiting is to be made, and false if none is.
func (m *Mount) LagEnd() (core.Tick, bool) {
	if len(m.late) == 0 {
		return 0, false
	}
	end := m.late[0].until
	for _, l := range m.late {
		end = min(end, l.until)
	}
	return max(end-m.now(), 1), true
}

// dropLate has the pages of in dropped at the daemon's next Read or later (Lag), then runs then: both at once
// where there is no page to read meanwhile, or with NoGap.
func (m *Mount) dropLate(in *inode, then func()) {
	gap := false
	for _, pg := range in.pages {
		if pg != nil {
			pg.owed, gap = true, true
		}
	}
	if !gap {
		then()
		return
	}
	l := lateDrop{f: func() { in.invalidate(0, -1); then() }}
	if m.lag != nil && !m.NoGap && m.lag.Chance(1, 4) {
		l.until = m.now() + core.Tick(m.lag.Below(uint64(maxLag)))
	}
	if m.late = append(m.late, l); m.NoGap {
		m.DropLate()
	}
}

// DropLate has each call that is yet to drop pages, and whose thread runs, drop them and go on.
func (m *Mount) DropLate() {
	late := m.late
	m.late = nil
	for _, l := range late {
		if l.until > m.now() {
			m.late = append(m.late, l)
			continue
		}
		l.f()
	}
}
