package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

// Make makes name in the root as open(2) with O_CREAT and O_EXCL does, closes it at once and, at
// most then, calls done with the open's errno, in no history: fuse_create_open (dir.c), then
// RELEASE. An ESTALE has the walk look the name up again, which done is told as it is.
func (m *Mount) Make(name string, pid uint32, done func(errno int32)) {
	m.send(&fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: 1, PID: pid, Name: []byte(name), Mode: 0o100644, Flags: 0o301}, func(errno int32, body []byte) error {
		if errno != 0 {
			done(errno)
			return nil
		}
		const entrySize = 128
		e, err := fuseproto.DecodeEntry(body[:min(len(body), entrySize)])
		if err != nil {
			return err
		}
		o, err := fuseproto.DecodeOpen(body[entrySize:])
		if err != nil {
			return err
		}
		m.closing[o.Fh] = true
		m.send(&fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, PID: pid, Fh: o.Fh, Flags: 1}, func(int32, []byte) error {
			delete(m.closing, o.Fh)
			return nil
		})
		done(0)
		return nil
	})
}

// Symlink makes name in the root a symlink to target and calls done with its errno, in no history.
func (m *Mount) Symlink(target, name string, pid uint32, done func(errno int32)) {
	m.send(&fuseproto.Request{Opcode: fuseproto.OpSymlink, NodeID: 1, PID: pid, Name: []byte(name), NewName: []byte(target)}, func(errno int32, _ []byte) error {
		done(errno)
		return nil
	})
}

// Unlink removes name from the root and calls done with its errno, in no history.
func (m *Mount) Unlink(name string, pid uint32, done func(errno int32)) {
	m.send(&fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: 1, PID: pid, Name: []byte(name)}, func(errno int32, _ []byte) error {
		done(errno)
		return nil
	})
}

// Rename renames from to to in the root and calls done with its errno, in no history.
func (m *Mount) Rename(from, to string, pid uint32, done func(errno int32)) {
	m.send(&fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: 1, PID: pid, Name: []byte(from), NewDir: 1, NewName: []byte(to)}, func(errno int32, _ []byte) error {
		done(errno)
		return nil
	})
}
