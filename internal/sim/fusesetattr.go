package sim

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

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
