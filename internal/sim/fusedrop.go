package sim

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Drop is a write of an inval_inode of every page of node ino by a thread of its own: the attributes go
// stale at once, and done runs when each page locked now is unlocked and dropped, at once for a node
// the kernel does not hold. A store may come ahead of it in frames, which raises the size (fuse_notify_store, dev.c);
// the byte it puts in a page goes with the page.
func (m *Mount) Drop(frames []byte, done func()) error {
	first := min(binary.LittleEndian.Uint32(frames), uint32(len(frames)))
	h, body, err := fuseproto.DecodeReply(frames[:first])
	if err != nil {
		return err
	}
	if h.Error == fuseproto.NotifyStore {
		ino, off, data, err := fuseproto.DecodeStore(body)
		if err != nil {
			return err
		}
		if in, end := m.inodes[ino], off+uint64(len(data)); in != nil && end > in.size {
			m.attrVersion++
			in.attrVersion, in.size = m.attrVersion, end
		}
		return m.Drop(frames[first:], done)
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
