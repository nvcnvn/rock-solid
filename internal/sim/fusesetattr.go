package sim

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Truncate sets the file's size with ftruncate(2): SETATTR of the size on the handle, attribute
// changes held off until it is answered, every page dropped only if the size changed. The daemon sets
// the times: a SETATTR of the size carries none (update_mtime, dir.c).
func (p *Process) Truncate(size int64) {
	p.start([OpWords]uint64{FileTruncate | p.held(), uint64(size)})
	p.file.in.sizeUnstable = true
	p.setattr(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: p.file.fh, Size: uint64(size)}, func(errno int32) {
		p.file.in.sizeUnstable = false
		p.finish([OpWords]uint64{uint64(errno)})
	})
}

// Recreate truncates the process's file by its name, as an open(2) with O_CREAT and O_TRUNC, closed at
// once, does where the kernel holds the name as absent, such as one another node has just renamed the
// file to: fuse_create_open (dir.c) sends CREATE with the open's flags and no SETATTR, taking the file
// for new, though the daemon finds it, and the reply names the inode the kernel already holds.
func (p *Process) Recreate(name string) {
	m, in := p.m, p.file.in
	p.start([OpWords]uint64{FileTruncate | p.held(), 0})
	version := m.attrVersion
	m.send(&fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: 1, PID: p.client, Name: []byte(name), Mode: 0o100644, Flags: 0o1101}, func(errno int32, body []byte) error {
		if errno != 0 {
			p.finish([OpWords]uint64{uint64(errno)})
			return nil
		}
		const entrySize = 128
		e, err := fuseproto.DecodeEntry(body[:min(len(body), entrySize)])
		if err != nil {
			return err
		}
		if e.NodeID != in.id {
			panic(fmt.Sprintf("sim: a CREATE of %q over the process's inode %#x opened %#x", name, in.id, e.NodeID))
		}
		o, err := fuseproto.DecodeOpen(body[entrySize:])
		if err != nil {
			return err
		}
		p.changeAttributes(in, &e.Attr, m.expiry(e.AttrValid, e.AttrValidNsec), version)
		if o.Flags&fuseproto.OpenKeepCache == 0 {
			in.invalidate(0, -1)
		}
		m.closing[o.Fh] = true
		m.send(&fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: in.id, PID: p.client, Fh: o.Fh, Flags: 1}, func(int32, []byte) error {
			delete(m.closing, o.Fh)
			return nil
		})
		p.finish([OpWords]uint64{0})
		return nil
	})
}

// Utimes sets the file's mtime by path, in no history: SETATTR of the mtime alone.
func (p *Process) Utimes(ns int64) {
	p.setattr(fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: uint64(ns / 1e9), MtimeNsec: uint32(ns % 1e9)}, func(int32) {})
}

// Stat is an fstat(2), in no history: a GETATTR that names no handle, once the attributes expired.
func (p *Process) Stat() { p.updateAttributes(false, func() {}) }

// setattr sends s and takes the reply's attributes as fuse_do_setattr (dir.c) does: whatever
// attr_version says, with a timeout of 0 if the attributes changed since the request was sent, and
// every page dropped only if the size changed, never at a new mtime.
func (p *Process) setattr(s fuseproto.Setattr, then func(errno int32)) {
	m, in := p.m, p.file.in
	version := m.attrVersion
	m.send(&fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: in.id, PID: p.client, Setattr: s}, func(errno int32, body []byte) error {
		if errno == 0 {
			sec, nsec, a, err := fuseproto.DecodeAttrOut(body)
			if err != nil {
				return err
			}
			in.expiry = m.expiry(sec, nsec)
			if in.attrVersion > version {
				in.expiry = 0
			}
			m.attrVersion++
			in.attrVersion, in.stale = m.attrVersion, false
			old := in.size
			in.size, in.mtime, in.mtimeNsec = a.Size, a.Mtime, a.MtimeNsec
			if old != a.Size {
				in.invalidate(0, -1)
			}
		}
		then(errno)
		return nil
	})
}

// DropCache drops the pages of node ino that hold no READ or WRITE, as echo 1 > /proc/sys/vm/drop_caches drops a FUSE
// file's clean pages, so its next reads go to the daemon whatever keep_cache said.
func (m *Mount) DropCache(ino uint64) {
	if in := m.inodes[ino]; in != nil {
		for i, pg := range in.pages {
			if pg != nil && !pg.locked && pg.writes == 0 {
				in.pages[i] = nil
			}
		}
	}
}
