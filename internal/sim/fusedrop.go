package sim

import (
	"errors"
	"slices"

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

// DropLate has each read that stored new attributes drop the pages, and go on.
func (m *Mount) DropLate() {
	late := m.late
	m.late = nil
	for _, f := range late {
		f()
	}
}
