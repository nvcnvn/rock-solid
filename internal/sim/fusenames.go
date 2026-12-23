package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

const (
	eexist = 17
	// entryOutSize is the size of fuse_entry_out, which leads a CREATE's reply.
	entryOutSize = 128
)

// PackName is a name's first 8 bytes as an operation's input word holds them, little-endian.
func PackName(name string) uint64 {
	var w uint64
	for i := range min(len(name), 8) {
		w |= uint64(name[i]) << (8 * i)
	}
	return w
}

// UnpackName is the name PackName packed, if of at most 8 bytes.
func UnpackName(w uint64) string {
	var b []byte
	for ; w != 0; w >>= 8 {
		b = append(b, byte(w))
	}
	return string(b)
}

// lockDir runs f once no other call holds the root directory's inode lock, which a create, an unlink and a
// rename each hold from before their lookup until they return (open_last_lookups, do_unlinkat and
// lock_rename, fs/namei.c), and lets go of it as f calls its argument.
func (p *Process) lockDir(f func(done func(out [OpWords]uint64))) {
	m := p.m
	if !m.ready || m.dirLocked {
		m.block(func() { p.lockDir(f) })
		return
	}
	m.dirLocked = true
	f(func(out [OpWords]uint64) {
		m.dirLocked = false
		p.finish(out)
	})
}

// Create makes name in the root directory and holds it open, as open(2) with flags, which hold
// O_CREAT and O_EXCL, does: a name the kernel finds present fails with EEXIST and sends no CREATE
// (fuse_atomic_open and fuse_create_open, dir.c). Its output is an open's.
func (p *Process) Create(name string, flags uint32) {
	if p.file != nil {
		panic("sim: process opens a second file")
	}
	m := p.m
	p.start([OpWords]uint64{FileCreate, uint64(flags), PackName(name)})
	p.lockDir(func(done func(out [OpWords]uint64)) {
		p.resolve(name, func(_ *inode, errno int32) {
			if errno == 0 {
				errno = eexist
			}
			if errno != enoent {
				done([OpWords]uint64{uint64(errno)})
				return
			}
			version := m.attrVersion
			m.send(&fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: 1, PID: p.client, Name: []byte(name), Mode: 0o100644, Flags: flags}, func(errno int32, body []byte) error {
				if errno != 0 {
					done([OpWords]uint64{uint64(errno)})
					return nil
				}
				e, err := fuseproto.DecodeEntry(body[:min(len(body), entryOutSize)])
				if err != nil {
					done([OpWords]uint64{eio})
					return err
				}
				o, err := fuseproto.DecodeOpen(body[entryOutSize:])
				if err != nil {
					done([OpWords]uint64{eio})
					return err
				}
				in := m.inode(e.NodeID)
				p.changeAttributes(in, &e.Attr, m.expiry(e.AttrValid, e.AttrValidNsec), version)
				m.setDentry(name, dentry{ino: e.NodeID, expiry: m.expiry(e.EntryValid, e.EntryValidNsec)})
				m.dirLocked = false
				p.opened(in, o, flags)
				return nil
			})
		})
	})
}

// Unlink removes name as unlink(2) does: fuse_unlink (dir.c) forgets the entry once the daemon
// removed it, or answered ENOENT. Its second output word is the inode the kernel held it as.
func (p *Process) Unlink(name string) {
	p.start([OpWords]uint64{FileUnlink, 0, PackName(name)})
	p.lockDir(func(done func(out [OpWords]uint64)) {
		p.change(name, "", &fuseproto.Request{Opcode: fuseproto.OpUnlink}, done, func(dentry) {})
	})
}

// Rename moves name to to, over what to names, as rename(2) does: fuse_rename_common (dir.c) moves
// the entry once the daemon renamed it, and forgets both on ENOENT. Its second output word is the
// inode the kernel held name as.
func (p *Process) Rename(name, to string) {
	p.start([OpWords]uint64{FileRename, 0, PackName(name), PackName(to)})
	p.lockDir(func(done func(out [OpWords]uint64)) {
		p.change(name, to, &fuseproto.Request{Opcode: fuseproto.OpRename, NewDir: 1, NewName: []byte(to)}, done, func(d dentry) { p.m.setDentry(to, d) })
	})
}

// change looks name up, and to if not empty, then sends r, which takes name away: done has its
// outcome, moved the entry name had once the daemon did it.
func (p *Process) change(name, to string, r *fuseproto.Request, done func(out [OpWords]uint64), moved func(d dentry)) {
	m := p.m
	p.resolve(name, func(in *inode, errno int32) {
		if errno != 0 {
			done([OpWords]uint64{uint64(errno)})
			return
		}
		send := func() {
			r.NodeID, r.PID, r.Name = 1, p.client, []byte(name)
			m.send(r, func(errno int32, _ []byte) error {
				d, held := m.dentries[name]
				if errno == 0 || errno == enoent || errno == eintr {
					delete(m.dentries, name)
					delete(m.dentries, to)
				}
				if errno == 0 && held {
					moved(d)
				}
				done([OpWords]uint64{uint64(errno), in.id})
				return nil
			})
		}
		if to == "" {
			send()
			return
		}
		p.resolve(to, func(_ *inode, errno int32) {
			if errno != 0 && errno != enoent {
				done([OpWords]uint64{uint64(errno)})
				return
			}
			send()
		})
	})
}

// lookup follows fuse_dentry_revalidate, fuse_lookup and fuse_lookup_name (dir.c): a name's entry
// is used until its timeout, then looked up again, and the reply's attributes are taken as from
// GETATTR. A reply of node ID 0 is a negative entry, kept for its timeout; an ENOENT error is not.
func (p *Process) lookup(name string, then func(*inode)) {
	p.resolve(name, func(in *inode, errno int32) {
		if errno != 0 {
			p.finish([OpWords]uint64{uint64(errno)})
			return
		}
		then(in)
	})
}

// resolve is lookup with a failure handed to then.
func (p *Process) resolve(name string, then func(in *inode, errno int32)) {
	m := p.m
	if d, ok := m.dentries[name]; ok && !m.expired(d.expiry) {
		if d.ino == 0 {
			then(nil, enoent)
			return
		}
		then(m.inodes[d.ino], 0)
		return
	}
	version := m.attrVersion
	m.send(&fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: 1, PID: p.client, Name: []byte(name)}, func(errno int32, body []byte) error {
		e, err := fuseproto.DecodeEntry(body)
		switch {
		case errno != 0:
			then(nil, errno)
			return nil
		case err != nil:
			then(nil, eio)
			return err
		case e.NodeID == 0:
			m.setDentry(name, dentry{expiry: m.expiry(e.EntryValid, e.EntryValidNsec)})
			then(nil, enoent)
			return nil
		}
		in := m.inode(e.NodeID)
		p.changeAttributes(in, &e.Attr, m.expiry(e.AttrValid, e.AttrValidNsec), version)
		m.setDentry(name, dentry{ino: e.NodeID, expiry: m.expiry(e.EntryValid, e.EntryValidNsec)})
		then(in, 0)
		return nil
	})
}

// inode is node id as the kernel holds it, from now on if not before (fuse_iget, inode.c).
func (m *Mount) inode(id uint64) *inode {
	in := m.inodes[id]
	if in == nil {
		in = &inode{id: id}
		m.inodes[id], m.ids = in, append(m.ids, id)
	}
	return in
}
