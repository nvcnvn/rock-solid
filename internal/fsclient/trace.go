package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// timesOrSize is the step a SETATTR of s, which m.sent recorded, ends as.
func timesOrSize(s *fuseproto.Setattr) trace.FileStep {
	if s.Valid&fuseproto.AttrSize != 0 {
		return trace.FileTruncated
	}
	return trace.FileTimed
}

// note records step of o on file ino, whose third value is whether the node holds writes no commit
// carried: it may, for all the node knows, of a session it left.
func (m *Machine) note(o *op, step trace.FileStep, ino, v uint64) {
	if m.cfg.Trace == nil {
		return
	}
	m.record(o, step, ino, v, m.dirty(o, ino))
}

// dirty is 1 if the node holds writes of file ino no commit carried, or may, of the session it left that o is of.
func (m *Machine) dirty(o *op, ino uint64) uint64 {
	if n := m.nodes[ino]; n != nil && n.wrote || o.under != m.cfg.Session {
		return 1
	}
	return 0
}

// wroteAt records step, one of a WRITE of o's of the bytes from off to end.
func (m *Machine) wroteAt(o *op, step trace.FileStep, off, end uint64) {
	if m.cfg.Trace == nil {
		return
	}
	m.record(o, step, o.req.NodeID, end, off<<1|m.dirty(o, o.req.NodeID))
}

func (m *Machine) noted(o *op, step trace.FileStep, ino, v uint64, w bool) {
	var b uint64
	if w {
		b = 1
	}
	m.record(o, step, ino, v, b)
}

// notedDrain records the answer o sends to its drain of n.
func (m *Machine) notedDrain(o *op, n *node) {
	var w uint64
	if n.wrote || o.under != m.cfg.Session {
		w = 1
	}
	if !o.ask.Cuts {
		w |= 2
	}
	m.record(o, trace.FileDrain, o.req.NodeID, o.ask.Term|o.ask.ID<<32, w)
}

func (m *Machine) record(o *op, step trace.FileStep, ino, v, w uint64) {
	if m.cfg.Trace != nil {
		m.cfg.Trace(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{ino, o.under, uint64(step), v, w}})
	}
}

// attrsAnswered records that o, a LOOKUP or GETATTR, answers with ino's attributes while no lease runs.
func (m *Machine) attrsAnswered(o *op, ino uint64) {
	if m.left == 0 {
		o.under = m.cfg.Session
		m.note(o, trace.FileShown, ino, 0)
	}
}

// sent records step, a Txn of o's that o.traced names until it is settled: answered, or refused.
func (m *Machine) sent(o *op, step trace.FileStep, ino, v, w uint64) {
	o.traced, o.tracedAs, o.under, o.twice = ino, step, m.cfg.Session, false
	m.record(o, step, ino, v, w)
}

// asks records that o asks to open file ino, once however often it asks.
func (m *Machine) asks(o *op, ino uint64) {
	if o.opening != ino {
		m.unopened(o)
		o.opening, o.under = ino, m.cfg.Session
		m.record(o, trace.FileOpening, ino, 0, 0)
	}
}

// unopened records that the open o asked for gives it no handle.
func (m *Machine) unopened(o *op) {
	if ino := o.opening; ino != 0 {
		o.opening = 0
		m.note(o, trace.FileRefused, ino, uint64(trace.FileOpening))
	}
}

// refused records that o's Txn, if one of those sent names, failed a check: it changed nothing, unless a
// copy sent before it did.
func (m *Machine) refused(o *op) {
	if o.twice {
		m.unanswered(o, trace.FileUnanswered)
		return
	}
	m.unanswered(o, trace.FileRefused)
}

// unanswered records step, FileRefused or FileUnanswered, of o's Txn, if one of those sent names.
func (m *Machine) unanswered(o *op, step trace.FileStep) {
	m.unopened(o)
	if ino := o.traced; ino != 0 {
		o.traced = 0
		m.note(o, step, ino, uint64(o.tracedAs))
	}
}

// settles records that o has the gap below its write, or below the size it sets, settled.
func (m *Machine) settles(o *op, ino uint64) {
	write := uint64(0)
	if o.req.Opcode == fuseproto.OpWrite {
		write = 1
	}
	m.sent(o, trace.FileSettles, ino, settlesTo(o), o.look.stale<<1|write)
}

// settlesTo is the end of o's write, or the size it sets.
func settlesTo(o *op) uint64 {
	if o.req.Opcode == fuseproto.OpWrite {
		return o.req.Offset + uint64(o.req.Size)
	}
	return o.look.end
}

// resends records that this session sends o's Txn, whose replay key names the one o was first sent under.
func (m *Machine) resends(o *op) {
	if m.cfg.Trace != nil && o.mreq.Session != m.cfg.Session {
		m.cfg.Trace(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{0, m.cfg.Session, uint64(trace.FileResends), o.mreq.Session, o.mreq.ID}})
	}
}

// answered records step, the answer of the Txn o sent.
func (m *Machine) answered(o *op, step trace.FileStep, v uint64) {
	if ino := o.traced; ino != 0 {
		o.traced = 0
		m.note(o, step, ino, v)
	}
}

// covered records a lock or unlock of o's that the session's key covers and stays as it is. An unlock
// a successor takes before it read whether there is a key has no record: the release it leads to has.
func (m *Machine) covered(o *op, fl *fileLocks) {
	switch {
	case lockMode(o.req.Lock.Type) != 0:
		m.note(o, trace.FileLockShared, fl.ino, uint64(fl.kind|fl.key))
	case fl.releasing == o && fl.key == 0:
		fl.releasing = nil
		m.note(o, trace.FileUnlocked, fl.ino, 0)
	case fl.releasing == o:
		fl.releasing = nil
		m.note(o, trace.FileKept, fl.ino, 0)
	case fl.key != 0 && fl.owner(o.req.LockOwner) >= 0:
		m.note(o, trace.FileUnlockShared, fl.ino, fl.left(o))
	}
}

// left is how many owners hold a lock of fl once o lets go, but for one whose release of the key runs.
func (fl *fileLocks) left(o *op) (n uint64) {
	after, _ := fl.after(o.req.LockOwner, &o.req)
	for _, w := range fl.owners {
		if w.id == after.id {
			w = after
		}
		if len(w.ranges) > 0 && (fl.releasing == nil || w.id != fl.releasing.req.LockOwner) {
			n++
		}
	}
	return n
}

// synced records step of o, its arrival or its answer, if it is a FLUSH, an FSYNC or a WRITE that syncs.
func (m *Machine) synced(o *op, step trace.FileStep) {
	if (o.req.Opcode != fuseproto.OpFlush && o.req.Opcode != fuseproto.OpFsync) || m.readersFlush(&o.req) || m.cfg.Trace == nil {
		return
	}
	w := m.dirty(o, o.req.NodeID)
	if step == trace.FileSync && o.write {
		w |= 2
	}
	m.record(o, step, o.req.NodeID, o.req.Unique, w)
}
