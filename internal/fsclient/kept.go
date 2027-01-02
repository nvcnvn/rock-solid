package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Kept is the memory a mount's write-back buffers lie in, which its holder keeps too, so that they
// outlive the daemon, and an index of what each file's writes still owe (docs/design/kept-buffers.md):
// a pool for the buffers and four calls. Each store of a call is made before the call returns,
// after every store of the calls before it.
type Kept interface {
	core.BufPool
	// Set makes e its file's entry, giving e its place in the index if it has none, and reports
	// false, storing nothing, when the index has no place left.
	Set(e *Entry) bool
	// Clear ends e's entry, if it has one, and takes back its place.
	Clear(e *Entry)
	// WriteState writes the mount's state as it is now, before any reply. After an error a successor finds the state
	// before it, so the machine makes no more calls that change the area, and the daemon must stop with nothing sent.
	WriteState() error
	// NewGeneration has every entry set so far count no more once the next state is written, which names a
	// generation above every earlier one, as the entries set from here on do.
	NewGeneration()
}

// Entry is what a successor needs of the writes of file Ino no commit carried: the bytes that no flush stored, in up to
// KeptSpans buffers, each of a chunk of its own, those on their way first, the rest zero; the end
// of the answered writes, End, and the ctime of the file the furthest was made under; and how far past the
// kernel's offset the mount placed its last O_APPEND WRITE. Index is its place in the index, 0 for none.
type Entry struct {
	Index uint32
	Ino   uint64
	End   uint64
	Ctime int64
	Shift uint64
	Spans [KeptSpans]Span
}

// KeptSpans is the most buffers a file's unsaved bytes lie in.
const KeptSpans = flights + 1

// Span is the bytes [Base, Hi) of a file in Buf, of Size bytes, which starts at file offset At; zero for none.
type Span struct {
	Buf          core.IOBuf
	Size         uint32
	At, Base, Hi uint64
}

// Holds reports bytes in a buffer.
func (e *Entry) Holds() bool { return e.Spans[0].Buf != core.NoBuf }

// buffers is the pool the write-back buffers come from.
func (m *Machine) buffers() core.BufPool {
	if m.cfg.Kept != nil {
		return m.cfg.Kept
	}
	return m.pool
}

// keep makes n's entry say what its answered writes owe now, or ends it once they owe nothing. Each change of
// that goes through here before anything that counts on it: a WRITE's answer, once its bytes are in place,
// as they are counted; and an unlock, a drain's answer, a release or a next WRITE sent through, once a flush, a
// commit, a cut or a loss ended a claim. A loss is told first (tellNow).
func (m *Machine) keep(n *node) { m.keepTo(n, min(n.written, n.acked)) }

// keepTo is keep with written for the end of n's writes.
func (m *Machine) keepTo(n *node, written uint64) {
	k := m.cfg.Kept
	if k == nil || m.halted {
		return
	}
	e := Entry{Index: n.entry.Index, Ino: n.entry.Ino}
	i := 0
	put := func(w *wbuf) {
		if w.buf != core.NoBuf && w.base < w.hi {
			e.Spans[i] = Span{w.buf, uint32(w.size), w.at, w.base, w.hi}
			i++
		}
	}
	for j := range n.sent {
		put(&n.sent[j])
	}
	put(&n.wb)
	if n.wrote && (e.Holds() || written > n.attr.Size && !m.plant.entryNoEnd) {
		e.End = written
	}
	if !e.Holds() && e.End == 0 {
		k.Clear(&n.entry)
		n.entry = Entry{Ino: n.entry.Ino}
		m.unkept(n, false)
		return
	}
	e.Ctime, e.Shift = n.wctime, n.shift
	if e != n.entry || n.unkept {
		n.entry = e
		m.unkept(n, !k.Set(&n.entry))
	}
}

// unkept notes whether the index had no place for n's entry, which the state then says of its handles.
func (m *Machine) unkept(n *node, full bool) {
	if n.unkept != full {
		n.unkept, m.changed = full, true
	}
}

// tellNow writes the mount's state in the middle of a step: one that lost acknowledged writes, once every handle
// and the file have the loss, as the entry that holds those writes ends after it and their buffer goes to
// the next file; or one that buffers an append (listFirst). One that failed halts the machine.
func (m *Machine) tellNow() {
	if m.cfg.Kept == nil || m.halted {
		return
	}
	if m.halted = m.cfg.Kept.WriteState() != nil; m.halted {
		return
	}
	for i := range m.appends {
		m.appends[i].saved = true
	}
}

// freeBuffer gives b back, unless the machine halted: b's entry then still names it.
func (m *Machine) freeBuffer(b core.IOBuf) {
	if !m.halted {
		m.buffers().Free(b)
	}
}

// newGeneration voids the entries of the session the mount left, or of one that ended before the daemon took it over,
// with the state written next.
func (m *Machine) newGeneration() {
	if m.cfg.Kept != nil && !m.plant.leftKeepsGeneration {
		m.cfg.Kept.NewGeneration()
	}
}

// listFirst writes the state that lists o, an O_APPEND WRITE about to be buffered, before its entry counts its
// bytes: a successor would else place the resent one after its own first copy. One at the
// kernel's own offset needs none if its file has no lock, held or asked for, and the newest state is
// written: a successor finds it no other place.
func (m *Machine) listFirst(o *op) {
	if m.cfg.Kept == nil || !o.placed || m.plant.listedLate {
		return
	}
	if !m.changed && o.req.Offset == o.from && !slices.ContainsFunc(m.locks, func(fl *fileLocks) bool { return fl.ino == o.req.NodeID }) {
		return
	}
	if slices.ContainsFunc(m.appends, func(a placed) bool { return !a.saved && a.Unique == o.req.Unique&^fuseproto.UniqueResend }) {
		m.tellNow()
	}
}
