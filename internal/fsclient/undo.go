package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Call is the system call the thread that sent a request waits in. When an O_DIRECT write past the
// size the kernel holds fails, even before any WRITE of it was sent, the kernel truncates the file to
// that size (fuse_direct_IO, fuse_do_truncate) by the SETATTR an ftruncate(2) sends, field for field.
// Only the call tells the two apart.
type Call uint8

const (
	// CallUnknown is one the driver can't read, and an io_uring's, which is either.
	CallUnknown Call = iota
	CallTruncate
	CallWrite
)

const handleSize = fuseproto.AttrSize | fuseproto.AttrFh

// asksCall has the driver say which call sent o, a SETATTR of the size through a handle. The open
// flags are no reason to skip one: a program can set O_DIRECT after its open, which the daemon sees at
// the next WRITE alone.
func (m *Machine) asksCall(o *op, out *Output) bool {
	s := &o.req.Setattr
	if o.asked || m.plant.truncHeldSize || o.req.Opcode != fuseproto.OpSetattr || s.Valid&handleSize != handleSize {
		return false
	}
	o.asked, o.from = true, s.Size
	out.Openers = append(out.Openers, Opener{Token: m.token(o, 0, waitOpener), PID: o.req.PID, Call: true})
	return true
}

// undone takes o, a SETATTR of n's size with n's attributes just read, for the kernel's own if a write
// call sent it, and lowers what n shows past the committed size. The kernel names the size it held as
// its write failed, so every byte this node acknowledged before lies under it, or as far past it as the
// node moved its appends (node.shift). Nothing is sent: a truncate would have every node drop what
// it wrote past its size and has not committed. What the failed call stored stays, unread past the size
// as a dead client's is.
func (m *Machine) undone(o *op, n *node) bool {
	if !o.asked || o.creds.Call != CallWrite || m.plant.undoCuts {
		return false
	}
	if to := o.from + n.shift; n.written > to {
		n.written = to
		m.keep(n)
		m.note(o, trace.FileUndone, o.req.NodeID, to)
	}
	n.failed, m.changed = false, true
	return true
}

// mayBeUndoing reports that o, whose caller the driver can't tell, came through a handle that may be O_DIRECT,
// which an older release's state does not say. Then what it cut to nothing may be what a failed write made of a
// file whose lost bytes nobody took away, so it ends no loss.
func (m *Machine) mayBeUndoing(o *op) bool {
	h := m.handles[o.req.Setattr.Fh]
	return o.asked && o.creds.Call == CallUnknown && h != nil && (h.odirect || h.adopted)
}

// mayUndo reports that o, whose caller the driver can't tell, may be the kernel's own and take away
// what is not the failed call's: bytes another node committed and the kernel was not told of, or,
// if a direct write of the file failed or o was sent before a restart, any. The kernel drops the answer
// to its own; a program that then asks the size may cut.
func (m *Machine) mayUndo(o *op, n *node) bool {
	s := &o.req.Setattr
	h := m.handles[s.Fh]
	if !o.asked || o.creds.Call != CallUnknown || m.plant.undoCuts || h == nil || !h.odirect {
		return false
	}
	size := shown(n).Size
	keep := min(max(o.from+n.shift, n.others), size)
	if s.Size >= size || (s.Size >= keep || n.told >= keep) && !n.failed && o.req.Unique&fuseproto.UniqueResend == 0 {
		return false
	}
	n.failed, m.changed = false, m.changed || n.failed
	return true
}
