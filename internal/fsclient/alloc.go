package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (m *Machine) internal(kind fuseproto.Opcode, slot uint32, out *Output) *op {
	o := m.newOp()
	o.req.Opcode, o.slot = kind, slot
	o.fs.Volume, o.fs.CaseIndex, o.fs.Req = m.cfg.Volume, false, nil
	switch kind {
	case opReserveInodes:
		_ = o.fs.ReserveInodes(slot)
		m.sendTxn(o, out)
	case opReadFree:
		m.get(o, 0, 0, meta.SlotFree, nil, out)
	case opReserveSlots:
		_ = o.fs.ReserveSlots(0)
		m.sendTxn(o, out)
	}
	return o
}

func (m *Machine) needSlots(out *Output) {
	if !m.alloc.NeedSlots() {
		return
	}
	if m.alloc.Free() {
		m.internal(opReserveSlots, 0, out)
	} else {
		m.internal(opReadFree, 0, out)
	}
}

// inode takes a new inode ID in dir's slot, or for a directory sequence 1 of a fresh slot;
// false holds the request until a reservation lands.
func (m *Machine) inode(o *op, dir bool, out *Output) bool {
	if dir {
		s, ok := m.alloc.Slot()
		m.needSlots(out)
		if ok {
			o.child, o.fresh, o.slot = uint64(s)<<meta.SeqBits|1, true, s
			return true
		}
		if !m.alloc.NoSlots() {
			m.blocked = append(m.blocked, o)
			return false
		}
	}
	slot := uint32(o.req.NodeID >> meta.SeqBits)
	id, ok := m.alloc.Inode(slot)
	if m.alloc.NeedInodes(slot) {
		m.internal(opReserveInodes, slot, out)
	}
	if !ok {
		m.blocked = append(m.blocked, o)
		return false
	}
	o.child = id
	return true
}
