package fsclient

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// FirstSent is a session the mount has left: the requests numbered up to Last, past the entry's
// before it, were first sent under it. The store recorded what they did under that session, so it
// is the one their replay keys name however many daemons and sessions follow, or a call that was
// done would be done again. The kernel numbers its requests upward.
type FirstSent struct{ Session, Last uint64 }

// firstSession is the session request id was first sent under.
func (m *Machine) firstSession(id uint64) uint64 {
	for _, s := range m.firstSent {
		if id <= s.Last {
			return s.Session
		}
	}
	return m.cfg.Session
}

// mutating gives o's Txns its replay key.
func (m *Machine) mutating(o *op) {
	id := o.req.Unique &^ fuseproto.UniqueResend
	m.unordered = m.unordered || id != 0 && id < m.lastID && o.req.Unique&fuseproto.UniqueResend == 0
	o.session, m.lastID = m.cfg.Session, max(m.lastID, id)
	o.mreq = meta.Request{Session: m.firstSession(id), Mount: m.cfg.Mount, ID: id}
	o.fs.Volume, o.fs.CaseIndex, o.fs.Req = m.cfg.Volume, m.cfg.CaseIndex, &o.mreq
}

// oldest is the lowest request ID in hand, or 0, which drops no record, while resending: the
// kernel requeues the dead daemon's requests ahead of every new one, but by hash bucket, not by
// ID (fs/fuse/dev.c fuse_resend), so a lower one may be unread yet. The mount's own requests carry
// no replay key and hold none back, though a commit may wait for a purge for long. It is 0 as well from
// the first request the kernel numbered below an earlier one, as more such may be unread.
func (m *Machine) oldest() uint64 {
	if (m.resending || m.unordered) && !m.plant.oldestResending {
		return 0
	}
	low := uint64(1<<64 - 1)
	for _, o := range m.ops {
		if o.req.Opcode < opReserveSlots && o.req.Unique != 0 {
			low = min(low, o.req.Unique&^fuseproto.UniqueResend)
		}
	}
	return low
}

// Unordered reports that the kernel numbers the mount's requests out of order, so the shards keep every
// replay record of the mount: naming an oldest request would refuse a lower one still to come.
func (g *Mount) Unordered() bool { return g.m != nil && g.m.unordered }

// ResumeFirstSent hands a mount that resumed a predecessor's session the sessions the state carried
// (FirstSent), before the session's first SetSession.
func (g *Mount) ResumeFirstSent(s []FirstSent) { g.resumedSent = s }

// FirstSent appends to dst the sessions the mount left with requests in hand, oldest first.
func (g *Mount) FirstSent(dst []FirstSent) []FirstSent {
	if g.m == nil {
		return append(dst, g.resumedSent...)
	}
	return append(dst, g.m.firstSent...)
}

// leaves notes that the requests taken so far, or resent and waiting, were first sent under
// session, if the mount leaves it. A request that waits and was not resent has yet to be sent.
func (g *Mount) leaves(session uint64) {
	if session == 0 || session == g.session {
		return
	}
	last := g.m.lastID
	for i := range g.waiting {
		if u := resentOrder(g.waiting[i].frame); u != 1<<64-1 {
			last = max(last, u)
		}
	}
	s := g.m.firstSent
	if len(s) == 0 && last > 0 || len(s) > 0 && last > s[len(s)-1].Last {
		g.m.firstSent = append(s, FirstSent{Session: session, Last: last})
	}
}

// resentOrder is a held frame's unique if the kernel resent it, else past every unique.
func resentOrder(frame []byte) uint64 {
	if u := binary.LittleEndian.Uint64(frame[8:]); u&fuseproto.UniqueResend != 0 {
		return u &^ fuseproto.UniqueResend
	}
	return 1<<64 - 1
}

// Resent counts the requests that wait for a session and that the kernel resent: right after a
// daemon adopted the mount, those its predecessor read and never answered.
func (g *Mount) Resent() int {
	n := 0
	for i := range g.waiting {
		if resentOrder(g.waiting[i].frame) != 1<<64-1 {
			n++
		}
	}
	return n
}

// forgetSent drops each session none of whose requests is in hand, once the replies of a pass are
// written: a crash before them has the kernel resend their requests. A lock request, which can
// wait for hours, has no replay key to name one.
func (g *Mount) forgetSent() {
	if g.m == nil || len(g.m.firstSent) == 0 {
		return
	}
	n, after := len(g.m.firstSent), uint64(0)
	g.m.firstSent = slices.DeleteFunc(g.m.firstSent, func(s FirstSent) bool {
		from := after
		after = s.Last
		of := func(id uint64) bool { id &^= fuseproto.UniqueResend; return id > from && id <= s.Last }
		return !slices.ContainsFunc(g.m.ops, func(o *op) bool { return !locking(o) && of(o.req.Unique) }) &&
			!slices.ContainsFunc(g.waiting, func(w waitingFrame) bool { return of(binary.LittleEndian.Uint64(w.frame[8:])) })
	})
	g.m.changed = g.m.changed || len(g.m.firstSent) != n
}
