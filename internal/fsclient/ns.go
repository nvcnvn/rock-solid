package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// up reads directory dir's parent into slot 0 unless the node holds it and o is no retry;
// it reports whether it read.
func (m *Machine) up(o *op, dir uint64, out *Output) bool {
	if dir == meta.RootInode || (m.node(dir).parent != 0 && !o.again) {
		return false
	}
	m.get(o, 0, dir, meta.InodeParent, nil, out)
	return true
}

// gotUp takes what up read; false when the directory is gone.
func (m *Machine) gotUp(o *op, dir uint64) bool {
	if dir == meta.RootInode || (m.node(dir).parent != 0 && !o.again) {
		return true
	}
	p, err := meta.DecodeParent(o.got[0].v)
	if !o.got[0].ok || err != nil {
		return false
	}
	m.node(dir).parent = p
	return true
}

func (m *Machine) build(o *op, err error, out *Output) {
	if err != nil {
		m.fail(o, EIO, out)
		return
	}
	m.sendTxn(o, out)
}

// The steps of a CREATE without O_EXCL whose name another node created first, which opens that
// file, or, once the file is gone, creates the name again, under a new inode once it read that file's.
const (
	createOpen = iota + 20
	createFetch
	createOpened
	createRegistered
)

// create serves CREATE, MKDIR, SYMLINK and MKNOD.
func (m *Machine) create(o *op, out *Output) {
	dir, mkdir := o.req.NodeID, o.req.Opcode == fuseproto.OpMkdir
	switch o.step {
	case createOpen:
		m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		o.step = createFetch
	case createFetch:
		if !o.got[0].ok {
			m.recreate(o, out)
			return
		}
		if !m.child(o, out) {
			return
		}
		if o.mode == meta.ModeDir {
			m.fail(o, EISDIR, out)
			return
		}
		if !m.lockOpen(o, m.node(o.child)) {
			return
		}
		m.node(o.child).last = max(m.node(o.child).last, o.seq)
		m.opening(o, o.child, out)
		o.step = createOpened
	case createOpened:
		if m.stale(o, o.child) {
			m.opening(o, o.child, out)
			return
		}
		n, ok := m.took(o, o.child)
		if !ok || m.unregistered(n) {
			m.unhold(o, o.child, out)
			o.child = 0
			m.recreate(o, out)
			return
		}
		if !o.asked {
			o.asked = true
			out.Openers = append(out.Openers, Opener{Token: m.token(o, 0), PID: o.req.PID})
			return
		}
		if !o.known || !mayOpen(&n.attr, &o.req, &o.creds) {
			m.fail(o, EACCES, out)
			return
		}
		if o.req.Flags&oTrunc != 0 && shown(n).Size > 0 {
			// The CREATE's replay key records its create's failed check, with which the
			// truncate's Txn under it would be answered.
			o.trunc, o.step, o.fs.Req = true, 0, nil
			o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrSize}
			m.setattr(o, out)
			return
		}
		m.handOut(o, n, o.child, true, out)
	case createRegistered:
		if m.older(o, o.child) {
			m.opening(o, o.child, out)
			return
		}
		var a meta.Attr
		if !o.got[0].ok || meta.DecodeAttr(o.got[0].v, &a) != nil || a.Nlink == 0 && m.opens(m.node(o.child)) == 0 {
			m.fail(o, ENOENT, out)
			return
		}
		m.handOut(o, m.node(o.child), o.child, true, out)
	case 0:
		switch {
		case len(o.req.Name) > NameMax || len(o.req.NewName) > SymlinkMax:
			m.fail(o, ENAMETOOLONG, out)
			return
		case o.req.Opcode == fuseproto.OpMknod && !special(uint64(o.req.Mode)):
			m.fail(o, EINVAL, out)
			return
		}
		o.step = 1
		if m.up(o, dir, out) {
			return
		}
		fallthrough
	case 1:
		if !m.gotUp(o, dir) {
			m.fail(o, ENOENT, out)
			return
		}
		o.step = 2
		fallthrough
	case 2:
		if o.child == 0 && !m.inode(o, mkdir, out) {
			return
		}
		o.attr = meta.Attr{Mode: uint64(o.req.Mode), Nlink: 1, UID: uint64(o.req.UID), GID: uint64(o.req.GID), Atime: o.now, Mtime: o.now, Ctime: o.now}
		up := m.node(dir).parent
		var err error
		switch o.req.Opcode {
		case fuseproto.OpMkdir:
			o.attr.Mode, o.attr.Nlink = meta.ModeDir|uint64(o.req.Mode)&^meta.ModeType, 2
			err = o.fs.Mkdir(dir, up, o.req.Name, o.child, &o.attr, o.fresh, o.now)
		case fuseproto.OpSymlink:
			o.attr.Mode, o.attr.Size = meta.ModeSymlink|0o777, uint64(len(o.req.NewName))
			err = o.fs.Create(dir, up, o.req.Name, o.child, &o.attr, o.req.NewName, o.now)
		default:
			if device(o.attr.Mode) {
				o.attr.Size = uint64(o.req.Rdev)
			}
			err = o.fs.Create(dir, up, o.req.Name, o.child, &o.attr, nil, o.now)
		}
		o.step = 3
		m.build(o, err, out)
	case -1:
		opens := o.req.Opcode == fuseproto.OpCreate
		if opens && !m.lockOpen(o, m.node(o.child)) {
			return
		}
		if o.fresh {
			m.alloc.Adopt(o.slot)
		}
		n := m.node(o.child)
		n.attr = o.attr
		m.change(n)
		n.cleared = m.seq + 1
		if !opens {
			if mkdir {
				n.parent = dir
			}
			n.lookups++
			e := m.entry(o.child, &o.attr)
			out.Replies = fuseproto.AppendEntry(out.Replies, o.req.Unique, &e)
			m.end(o, out)
		} else {
			m.opening(o, o.child, out)
			o.step = createRegistered
		}
	}
}

// mayOpen reports whether r's opener, of credentials c beyond the request's, may open a file of
// attributes a with r's access mode, as open(2) checks: a CREATE reply makes the kernel skip that
// check (FMODE_CREATED in fs/namei.c's do_open), so a CREATE that opens a file already there
// checks it. CAP_DAC_OVERRIDE opens any file, whatever the uid; otherwise only the first class
// the opener is in counts: owner, then group, by its gid or a supplementary group, then other.
func mayOpen(a *meta.Attr, r *fuseproto.Request, c *Creds) bool {
	want := [4]uint64{4, 2, 6, 6}[r.Flags&3]
	if r.Flags&oTrunc != 0 {
		want |= 2
	}
	bits := a.Mode & 7
	switch {
	case c.Override:
		return true
	case uint64(r.UID) == a.UID:
		bits = a.Mode >> 6 & 7
	case uint64(r.GID) == a.GID || slices.Contains(c.Groups, uint32(a.GID)):
		bits = a.Mode >> 3 & 7
	}
	return bits&want == want
}

// recreate sends a CREATE whose name was taken, and freed before it read the file, from step 0
// again under a replay ID of its own, its unique with bit 0 set, which the kernel never sets in a
// request's: the first ID's record replays the failed check. A second loss answers EEXIST.
func (m *Machine) recreate(o *op, out *Output) {
	if o.mreq.ID&1 != 0 {
		m.fail(o, EEXIST, out)
		return
	}
	o.mreq.ID |= 1
	o.step = 0
	m.run(o, out)
}

// child decodes the entry read into slot 0; false when absent, with ENOENT answered.
func (m *Machine) child(o *op, out *Output) bool {
	if !o.got[0].ok {
		m.fail(o, ENOENT, out)
		return false
	}
	c, mode, err := meta.DecodeEntry(o.got[0].v)
	if err != nil {
		m.fail(o, EIO, out)
		return false
	}
	o.child, o.mode = c, mode
	return true
}

// tookAttr decodes the attributes read into slot s into a; false when the inode is gone.
func tookAttr(o *op, s int, a *meta.Attr) bool {
	return o.got[s].ok && meta.DecodeAttr(o.got[s].v, a) == nil
}

// unlink serves UNLINK and RMDIR.
func (m *Machine) unlink(o *op, out *Output) {
	dir, rmdir := o.req.NodeID, o.req.Opcode == fuseproto.OpRmdir
	switch o.step {
	case 0:
		m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		o.step = 1
	case 1:
		if !m.child(o, out) {
			return
		}
		switch {
		case rmdir && o.mode != meta.ModeDir:
			m.fail(o, ENOTDIR, out)
		case rmdir:
			o.step = 3
			m.build(o, o.fs.Rmdir(dir, o.req.Name, o.child, o.now), out)
		case o.mode == meta.ModeDir:
			m.fail(o, EISDIR, out)
		default:
			m.get(o, 0, o.child, meta.InodeAttr, nil, out)
			o.step = 2
		}
	case 2:
		if !tookAttr(o, 0, &o.attr) {
			o.step, o.again = 0, true
			m.run(o, out)
			return
		}
		o.step = 3
		m.build(o, o.fs.Unlink(dir, o.req.Name, o.child, &o.attr, o.now), out)
	case -1:
		if n := m.nodes[o.child]; n != nil && n.attr.Nlink > 0 {
			n.attr.Nlink--
			m.change(n)
		}
		m.empty(o, out)
	}
}

// rename serves a rename within one directory; one across directories is EXDEV until the rest of
// the namespace, so mv copies.
func (m *Machine) rename(o *op, out *Output) {
	dir := o.req.NodeID
	switch o.step {
	case 0:
		if o.req.NewDir != dir {
			m.fail(o, EXDEV, out)
			return
		}
		if len(o.req.NewName) > NameMax {
			m.fail(o, ENAMETOOLONG, out)
			return
		}
		m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		m.get(o, 1, dir, meta.InodeEntry, o.req.NewName, out)
		o.step = 1
	case 1:
		if !m.child(o, out) {
			return
		}
		o.over = 0
		if o.got[1].ok {
			over, omode, err := meta.DecodeEntry(o.got[1].v)
			if err != nil {
				m.fail(o, EIO, out)
				return
			}
			switch {
			case o.mode == meta.ModeDir && omode != meta.ModeDir:
				m.fail(o, ENOTDIR, out)
				return
			case o.mode != meta.ModeDir && omode == meta.ModeDir:
				m.fail(o, EISDIR, out)
				return
			}
			o.over, o.omode = over, omode
			if over != o.child {
				m.get(o, 2, over, meta.InodeAttr, nil, out)
			}
		}
		o.step = 2
		m.run(o, out)
	case 2:
		r := meta.Rename{SrcDir: dir, DstDir: dir, Src: o.req.Name, Dst: o.req.NewName, Child: o.child, ChildMode: o.mode, Over: o.over}
		if o.over != 0 && o.over != o.child {
			if !tookAttr(o, 2, &o.attr) {
				o.step, o.again = 0, true
				m.run(o, out)
				return
			}
			r.OverAttr = &o.attr
		}
		o.step = 3
		m.build(o, o.fs.Rename(&r, o.now), out)
	case -1:
		if n := m.nodes[o.over]; o.over != o.child && n != nil && n.attr.Nlink > 0 {
			n.attr.Nlink--
			m.change(n)
		}
		m.empty(o, out)
	}
}

func setTime(t uint64, ns uint32) int64 { return int64(t)*1e9 + int64(ns) }

// setattr serves SETATTR of mode, owner, times and size. A smaller size is a truncate, which
// cuts the node's own writes past it too; one past the committed size waits for a purge a
// truncate the node took may have left pending, even below the node's own writes, as it commits
// that size over the purge's range. A CREATE with O_TRUNC of a file another node created first truncates it
// here, as the kernel, which takes the file for created, sends no SETATTR, and then opens it.
func (m *Machine) setattr(o *op, out *Output) {
	ino := o.req.NodeID
	if o.trunc {
		ino = o.child
	}
	n := m.node(ino)
	s := &o.req.Setattr
	resize := s.Valid&fuseproto.AttrSize != 0 && s.Size != shown(n).Size
	switch o.step {
	case writePurge:
		if !m.purged(o, n) {
			m.purge(o, ino, true, out)
			return
		}
		o.step = 0
		m.setattr(o, out)
	case 0:
		if !m.lock(o, n) {
			return
		}
		m.fetch(o, ino, o.again || n.attr.Mode&meta.ModeType == meta.ModeDir, out)
		if resize {
			m.purge(o, ino, false, out)
		}
		o.step = 1
	case 1:
		if _, ok := m.took(o, ino); !ok {
			m.fail(o, ENOENT, out)
			return
		}
		a := o.attr
		var pending *meta.Purge
		if resize && o.got[3].ok {
			p, err := meta.DecodePurge(o.got[3].v)
			if err != nil {
				m.fail(o, EIO, out)
				return
			}
			pending = &p
		}
		if resize && s.Size > a.Size && (!m.purged(o, n) || m.unpurged(n)) {
			m.unlock(o, out)
			m.purge(o, ino, pending != nil, out)
			o.step = writePurge
			return
		}
		b, f := a, o.fields[:0]
		if s.Valid&fuseproto.AttrMode != 0 {
			b.Mode = a.Mode&meta.ModeType | uint64(s.Mode)&^meta.ModeType
			f = append(f, meta.Field{Off: meta.AttrMode, V: b.Mode})
		}
		if s.Valid&fuseproto.AttrUID != 0 {
			b.UID = uint64(s.UID)
			f = append(f, meta.Field{Off: meta.AttrUID, V: b.UID})
		}
		if s.Valid&fuseproto.AttrGID != 0 {
			b.GID = uint64(s.GID)
			f = append(f, meta.Field{Off: meta.AttrGID, V: b.GID})
		}
		switch {
		case s.Valid&fuseproto.AttrAtimeNow != 0:
			b.Atime = o.now
		case s.Valid&fuseproto.AttrAtime != 0:
			b.Atime = setTime(s.Atime, s.AtimeNsec)
		}
		if b.Atime != a.Atime {
			f = append(f, meta.Field{Off: meta.AttrAtime, V: meta.TimeField(b.Atime)})
		}
		switch {
		case s.Valid&fuseproto.AttrMtimeNow != 0:
			b.Mtime = o.now
		case s.Valid&fuseproto.AttrMtime != 0:
			b.Mtime = setTime(s.Mtime, s.MtimeNsec)
		}
		if b.Mtime != a.Mtime {
			f = append(f, meta.Field{Off: meta.AttrMtime, V: meta.TimeField(b.Mtime)})
		}
		if resize && s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) == 0 {
			b.Mtime = meta.Mtime(a.Mtime, o.now, 0)
		}
		b.Ctime = max(o.now, a.Ctime+1)
		if resize {
			b.Size = s.Size
		}
		o.attr = b
		o.step = 3
		switch {
		case a.Mode&meta.ModeType == meta.ModeDir:
			m.build(o, o.fs.SetDirAttr(ino, n.parent, o.now, f...), out)
		case resize && b.Size < shown(n).Size:
			m.build(o, o.fs.Truncate(ino, &a, &b, pending), out)
		default:
			m.build(o, o.fs.SetAttr(ino, &a, &b, nil), out)
		}
	case -1:
		cut := s.Valid&fuseproto.AttrSize != 0 && o.attr.Size == s.Size && s.Size < shown(n).Size
		n.attr = o.attr
		m.change(n)
		if cut {
			n.written, n.lowered = min(n.written, n.attr.Size), m.seq
			switch s := n.attr.Size; {
			case m.plant.daemonPunch:
				n.zeroAt, n.zeroEnd = s, min((s/core.ChunkSize+1)*core.ChunkSize, s+64<<10)
			case m.plant.tailInMemory && s%core.BlockSize != 0:
				n.zeroAt, n.zeroEnd = s, (s/core.BlockSize+1)*core.BlockSize
			}
		}
		if o.trunc {
			m.handOut(o, n, ino, true, out)
			return
		}
		a := shown(n)
		fa := fuseAttr(ino, &a)
		_, valid := m.timeouts(ino, a.Mode)
		out.Replies = fuseproto.AppendAttr(out.Replies, o.req.Unique, valid.sec, valid.nsec, &fa)
		m.end(o, out)
	}
}
