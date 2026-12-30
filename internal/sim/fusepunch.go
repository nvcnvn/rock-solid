package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

// Punch zeroes n bytes from off with fallocate(2) of FALLOC_FL_PUNCH_HOLE and FALLOC_FL_KEEP_SIZE, as fuse_file_fallocate (file.c)
// does: once the daemon answered, whole pages are dropped, the bytes of the pages at its ends zeroed (truncate_pagecache_range), and
// the attributes are stale. A daemon without FALLOCATE fails it.
func (p *Process) Punch(off, n int64) {
	p.start([OpWords]uint64{FilePunch | p.held(), uint64(off), uint64(n)})
	h := p.file
	p.m.send(&fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: h.in.id, PID: p.client, Fh: h.fh, Offset: uint64(off), Length: uint64(n),
		OpFlags: fuseproto.FallocKeepSize | fuseproto.FallocPunchHole}, func(errno int32, _ []byte) error {
		if errno == 0 {
			h.in.zero(off, off+n)
		}
		h.in.stale = true
		p.finish([OpWords]uint64{uint64(errno)})
		return nil
	})
}

// zero drops the whole pages of from to to and zeroes the rest of the range in the pages held.
func (in *inode) zero(from, to int64) {
	first, last := (from+PageSize-1)/PageSize, to/PageSize-1
	if first <= last {
		in.invalidate(first, last)
	}
	for _, i := range []int64{from / PageSize, to / PageSize} {
		if pg := in.page(i); pg != nil && (i < first || i > last) {
			clear(pg.data[max(from-i*PageSize, 0):max(min(to-i*PageSize, PageSize), 0)])
		}
	}
}

// Link names the file of name to as well, as link(2) does: a name the kernel finds present fails with EEXIST and sends no LINK
// (filename_create, fs/namei.c), and the reply's entry is taken as a lookup's (create_new_entry, dir.c). Its second output word is the inode.
func (p *Process) Link(name, to string) {
	m := p.m
	p.start([OpWords]uint64{FileLink, 0, PackName(name), PackName(to)})
	p.resolve(name, func(in *inode, errno int32) {
		if errno != 0 {
			p.finish([OpWords]uint64{uint64(errno)})
			return
		}
		p.lockDir(func(done func(out [OpWords]uint64)) {
			p.resolve(to, func(_ *inode, errno int32) {
				if errno == 0 {
					errno = eexist
				}
				if errno != enoent {
					done([OpWords]uint64{uint64(errno), in.id})
					return
				}
				m.send(&fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: 1, PID: p.client, OldNodeID: in.id, Name: []byte(to)}, func(errno int32, body []byte) error {
					if errno != 0 {
						done([OpWords]uint64{uint64(errno), in.id})
						return nil
					}
					e, err := fuseproto.DecodeEntry(body)
					if err != nil {
						done([OpWords]uint64{eio, in.id})
						return err
					}
					p.changeAttributes(in, &e.Attr, m.expiry(e.AttrValid, e.AttrValidNsec), 0)
					m.setDentry(to, dentry{ino: e.NodeID, expiry: m.expiry(e.EntryValid, e.EntryValidNsec)})
					done([OpWords]uint64{0, e.NodeID})
					return nil
				})
			})
		})
	})
}
