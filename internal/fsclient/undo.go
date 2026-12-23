package fsclient

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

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

// undoes sets what o, a SETATTR of n's size with n's attributes just read, cuts to. The kernel's own
// truncate names the size it held as its write failed, so every byte this node acknowledged before
// lies under it, or as far past it as the node moved its appends (node.shift): it cuts down to there,
// and to nothing another node committed, which the kernel may not have heard of, and never grows the
// file, which another node may have cut. A program's cuts as asked. One that may be either fails,
// reported by false, if it would cut bytes the kernel was not told of: the kernel drops the answer to
// its own, and a program that then asks the size may cut.
func (m *Machine) undoes(o *op, n *node) bool {
	s := &o.req.Setattr
	h := m.handles[s.Fh]
	if o.req.Opcode != fuseproto.OpSetattr || !o.asked || o.creds.Call == CallTruncate || m.plant.undoCuts {
		return true
	}
	size := shown(n).Size
	keep := min(max(o.from+n.shift, n.others), size)
	if o.creds.Call == CallWrite {
		s.Size = keep
		return true
	}
	if s.Size >= keep || h == nil || !h.odirect || n.told >= keep && !n.failed && o.req.Unique&fuseproto.UniqueResend == 0 {
		return true
	}
	n.failed = false
	return false
}
