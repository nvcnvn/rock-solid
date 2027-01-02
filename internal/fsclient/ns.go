package fsclient

import (
	"bytes"
	"errors"
	"math"
	"slices"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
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
	if o.rebuilt > 0 && o.fs.Txn.Replay != nil && o.stamps() {
		if err := o.fs.Stamp(o.req.NodeID, o.attr.Size, o.rebuilt); err != nil {
			m.fail(o, EIO, out)
			return
		}
	}
	m.sendTxn(o, out)
}

// The steps of a CREATE without O_EXCL whose name another node created first, which opens that
// file, or, once the file is gone, creates the name again (remake), under a new inode once it read that file's.
const (
	createOpen = iota + 20
	createFetch
	createOpened
	createRegistered
	// stepReread is any call's (readLeft). A create's replay record names the inode it reads: a first send
	// the daemon lost the answer to made it, not the one this send drew, and another node may have
	// truncated it since, so an extension waits to read its purge entry absent.
	stepReread
	// stepShown is any call's whose Txn landed (showable).
	stepShown
)

// create serves CREATE, MKDIR, SYMLINK and MKNOD.
// modeSetgid is S_ISGID: what is made in a directory that has it takes the directory's group,
// and a directory made there has it too, as on a local filesystem; the kernel leaves both to us.
const modeSetgid = 0o2000

func (m *Machine) create(o *op, out *Output) {
	dir, mkdir := o.req.NodeID, o.req.Opcode == fuseproto.OpMkdir
	switch o.step {
	case createOpen:
		m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		o.step = createFetch
	case createFetch:
		if !o.got[0].ok {
			m.remake(o, out)
			return
		}
		m.leaveMade(o, out)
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
		if m.lapsed(o) {
			return
		}
		if m.stale(o, o.child) {
			m.opening(o, o.child, out)
			return
		}
		n, ok := m.took(o, o.child)
		if !ok || m.unregistered(n) {
			m.unregister(o, out)
			m.unhold(o, o.child, out)
			o.child = 0
			m.remake(o, out)
			return
		}
		if !o.asked {
			o.asked = true
			out.Openers = append(out.Openers, Opener{Token: m.token(o, 0, waitOpener), PID: o.req.PID})
			return
		}
		if !o.known || !mayOpen(&n.attr, &o.req, &o.creds) {
			m.fail(o, EACCES, out)
			return
		}
		if a := shown(n); o.req.Flags&oTrunc != 0 && (a.Size > 0 || o.req.UID != 0 && privsKept(o, a.Mode, a.GID) != a.Mode) {
			// The truncate goes under the second replay ID, as the first may record the create's
			// failed check. Once a create went under the second too, the kernel walks the path
			// again, and truncates by a SETATTR.
			if o.mreq.ID&1 != 0 && !o.opens {
				m.fail(o, ESTALE, out)
				return
			}
			o.mreq.ID |= 1
			o.trunc, o.step = true, 0
			o.req.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrSize}
			m.setattr(o, out)
			return
		}
		m.handOut(o, n, o.child, true, out)
	case createRegistered:
		there := o.unheard || o.replayed
		if there && m.lapsed(o) {
			return
		}
		if m.older(o, o.child) || there && m.overtaken(o.child, o.fetch) {
			m.opening(o, o.child, out)
			return
		}
		var a meta.Attr
		if o.got[0].ok && meta.DecodeAttr(o.got[0].v, &a) != nil {
			m.fail(o, EIO, out)
			return
		}
		if !o.got[0].ok || a.Nlink == 0 && m.opens(m.node(o.child)) == 0 {
			m.fail(o, ESTALE, out)
			return
		}
		m.took(o, o.child)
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
		if o.fresh {
			o.child, o.fresh = 0, false
		}
		o.step = 1
		up, bare := m.up(o, dir, out), m.node(dir).attr.Nlink == 0
		if bare {
			// A successor that adopted the mount holds no attributes until the kernel asks again.
			m.get(o, 1, dir, meta.InodeAttr, nil, out)
		}
		if up || bare {
			return
		}
		fallthrough
	case 1:
		if !m.gotUp(o, dir) {
			m.fail(o, ENOENT, out)
			return
		}
		if o.attr = m.node(dir).attr; o.attr.Nlink == 0 && !tookAttr(o, 1, &o.attr) {
			m.fail(o, ENOENT, out)
			return
		}
		o.step = 2
		fallthrough
	case 2:
		if o.child == 0 && !m.inode(o, mkdir, out) {
			return
		}
		if o.req.Opcode == fuseproto.OpCreate && !m.lockOpen(o, m.node(o.child)) {
			return
		}
		p := o.attr
		o.attr = meta.Attr{Mode: uint64(o.req.Mode), Nlink: 1, UID: uint64(o.req.UID), GID: uint64(o.req.GID), Atime: o.now, Mtime: o.now, Ctime: o.now}
		var setgid uint64
		if p.Mode&modeSetgid != 0 {
			o.attr.GID, setgid = p.GID, modeSetgid
		}
		up := m.node(dir).parent
		var err error
		switch o.req.Opcode {
		case fuseproto.OpMkdir:
			o.attr.Mode, o.attr.Nlink = meta.ModeDir|uint64(o.req.Mode)&^meta.ModeType|setgid, 2
			err = o.fs.Mkdir(dir, up, o.req.Name, o.child, &o.attr, o.fresh, o.now)
		case fuseproto.OpSymlink:
			o.attr.Mode, o.attr.Size = meta.ModeSymlink|0o777, uint64(len(o.req.NewName))
			err = o.fs.Create(dir, up, o.req.Name, o.child, &o.attr, o.req.NewName, o.now)
		default:
			if device(o.attr.Mode) {
				o.attr.Size = uint64(o.req.Rdev)
			}
			if o.req.Opcode == fuseproto.OpCreate {
				o.attr.AllocEnd = 1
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
		brought := o.brought && !m.older(o, o.child)
		if o.fresh {
			m.alloc.Adopt(o.child)
		}
		n := m.node(o.child)
		// A read since the Txn landed, as a LOOKUP's of a name another node gave the inode, shows what that node
		// changed too.
		read := n.attr.Mode != 0 && !o.replayed
		if !m.passed(n, &o.attr) && !read {
			m.bring(n, &o.attr, &o.attr)
			if !o.replayed {
				n.cleared = m.seq + 1
			}
		}
		if !opens {
			if mkdir && !read {
				n.parent = dir
			}
			n.lookups++
			a := shown(n)
			e := m.madeEntry(o, o.child, &a)
			out.Replies = fuseproto.AppendEntry(out.Replies, o.req.Unique, &e)
			m.end(o, out)
		} else if o.step = createRegistered; brought {
			m.asks(o, o.child)
			o.fetch = m.seq
			m.create(o, out)
		} else {
			m.opening(o, o.child, out)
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

// child decodes the entry read into slot 0; false when absent, with the request failed ENOENT.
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

// unlink serves UNLINK and RMDIR. A first send takes the entry the last LOOKUP read and the
// file's attributes while the machine's caches hold them, and reads only what they miss: the Txn
// checks both, and a failed check of either, not emptiness, sends it again from fresh reads. One that then
// finds another directory answers ESTALE: the kernel would take the one it looked up for removed.
func (m *Machine) unlink(o *op, out *Output) {
	dir, rmdir := o.req.NodeID, o.req.Opcode == fuseproto.OpRmdir
	cache := !o.again && o.mreq.ID&1 == 0 && o.req.Unique&fuseproto.UniqueResend == 0
	cached := false
	switch o.step {
	case 0:
		l := &m.looked
		cached = cache && m.tick < l.until && l.dir == dir && bytes.Equal(l.name, o.req.Name) && (l.mode == meta.ModeDir) == rmdir
		if !cached {
			m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
			o.step = 1
			return
		}
		o.child, o.mode = l.child, l.mode
		fallthrough
	case 1:
		was := o.child
		if !cached && !m.child(o, out) {
			return
		}
		switch n := m.nodes[o.child]; {
		case rmdir && o.mode != meta.ModeDir:
			m.fail(o, ENOTDIR, out)
		case rmdir && was != 0 && was != o.child:
			m.fail(o, ESTALE, out)
		case rmdir:
			o.step = 3
			m.build(o, o.fs.Rmdir(dir, o.req.Name, o.child, o.now), out)
		case o.mode == meta.ModeDir:
			m.fail(o, EISDIR, out)
		case cache && n != nil && m.tick < n.xUntil:
			o.attr, o.step = n.attr, 3
			m.build(o, o.fs.Unlink(dir, o.req.Name, o.child, &o.attr, o.now), out)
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
		if m.sticky(o, dir) && o.attr.UID != uint64(o.req.UID) {
			m.fail(o, ESTALE, out)
			return
		}
		o.step = 3
		m.build(o, o.fs.Unlink(dir, o.req.Name, o.child, &o.attr, o.now), out)
	case -1:
		if n := m.nodes[o.child]; !o.replayed && n != nil && n.attr.Nlink > 0 {
			n.attr.Nlink--
			m.change(n)
		}
		// The Txn checked o.attr; n's may be from before another node's link. An RMDIR reads none.
		if !o.replayed && o.attr.Nlink == 1 {
			m.nameGone(o.child)
		}
		m.empty(o, out)
	}
}

const (
	modeSetuid    = 0o4000
	modeGroupExec = 0o010
)

// killsPrivs reports whether o drops a regular file's setuid and setgid bits as Linux does on a
// change to its contents by a caller without CAP_FSETID, which the kernel sends as a SETATTR
// that keeps a setgid bit the caller's groups should drop: any SETATTR of nothing, and under
// default_permissions any but one of times from a caller neither root nor the owner. An O_TRUNC
// CREATE that opens a file another node made drops them itself, unless from root.
func killsPrivs(o *op, a *meta.Attr) bool {
	v := o.req.Setattr.Valid
	switch {
	case a.Mode&meta.ModeType != meta.ModeFile:
		return false
	case o.trunc:
		return o.req.UID != 0
	case v&^(fuseproto.AttrFh|fuseproto.AttrLockOwner) == 0:
		return true
	}
	return v&(fuseproto.AttrMode|fuseproto.AttrUID|fuseproto.AttrGID|fuseproto.AttrSize) != 0 &&
		o.req.UID != 0 && uint64(o.req.UID) != a.UID
}

// privsKept is a file's mode less the bits a change to its contents drops: setuid, and setgid when
// the file is group-executable or o's caller is outside its group gid.
func privsKept(o *op, mode, gid uint64) uint64 {
	mode &^= modeSetuid
	if mode&modeGroupExec != 0 || uint64(o.req.GID) != gid && !slices.Contains(o.creds.Groups, uint32(gid)) {
		mode &^= modeSetgid
	}
	return mode
}

// maxTime is the largest time a call sets, 2262-04-11T23:28:56Z: a file's ctime goes past its mtime at
// every change, so the 2^40 ns above it are left for the changes since.
const maxTime = math.MaxInt64 - 1<<40

// setTime is a call's seconds and nanoseconds as a stored time, held within what one can say.
func setTime(t uint64, ns uint32) int64 {
	const second = 1_000_000_000
	sec := min(max(int64(t), math.MinInt64/second), maxTime/second)
	return min(sec*second+int64(ns), maxTime)
}

// setattr serves SETATTR of mode, owner, times and size. A larger size is EFBIG past the largest
// file and counts against the volume's size as a WRITE's growth does; a smaller one is a truncate, which
// cuts the node's own writes past it too; one past the committed size waits while the file's
// purge is pending, even below the node's own writes, as it commits that size over the purge's
// range, its Txn checking the entry absent, as the read of it may precede the attributes', and
// then looks at the bytes it would show. A CREATE with O_TRUNC of a file another node created first truncates it
// here, as the kernel, which takes the file for created, sends no SETATTR, and then opens it.
// A size is compared with the one its own fetch reads, never the one held, which another node's
// close may have passed; one that only the node's own uncommitted writes reach is committed. A file's mtime set by the caller commits the node's writes acknowledged
// before it, their size included, so no later commit moves it back to their time.
func (m *Machine) setattr(o *op, out *Output) {
	ino := o.req.NodeID
	if o.trunc {
		ino = o.child
	}
	n := m.node(ino)
	s := &o.req.Setattr
	was := shown(n).Size
	resize := s.Valid&fuseproto.AttrSize != 0 && (!m.plant.truncHeldSize || s.Size != shown(n).Size)
	switch o.step {
	case writePurge:
		if !m.purged(o, n) {
			m.purge(o, ino, true, out)
			return
		}
		o.step = 0
		m.setattr(o, out)
	case 0, writeQuota:
		if resize && s.Size > core.ChunkSize<<32 {
			m.fail(o, EFBIG, out)
			return
		}
		if resize && !m.fits(o, n, s.Size, nil, out) || !m.lock(o, n) {
			return
		}
		o.carry = n.wrote && !m.plant.timesLeaveWrites && o.req.Opcode == fuseproto.OpSetattr && s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) != 0
		if (resize || o.carry) && !m.flush(o, n, out) {
			return
		}
		o.step = 1
		m.fetch(o, ino, o.again || n.attr.Mode&meta.ModeType == meta.ModeDir, out)
		if resize || o.carry {
			m.purge(o, ino, false, out)
		}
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
		if o.req.Opcode == fuseproto.OpFallocate {
			s.Size = max(o.req.Offset+o.req.Length, shown(n).Size)
		}
		if m.asksCall(o, out) {
			return
		}
		if m.undone(o, n) {
			if m.showable(o, ino, out) {
				m.attrSet(o, n, ino, out)
			}
			return
		}
		if m.mayUndo(o, n) {
			m.fail(o, EIO, out)
			return
		}
		if resize {
			was = shown(n).Size
		}
		b, f := a, o.fields[:0]
		switch resize = resize && (s.Size != shown(n).Size || s.Size != a.Size && !m.plant.truncShownSkipped); {
		case resize:
			b.Size = s.Size
		case o.carry:
			b.Size = shown(n).Size
		}
		if b.Size > a.Size && !m.purged(o, n) {
			m.unlock(o, out)
			o.step = writePurge
			m.purge(o, ino, pending != nil, out)
			return
		}
		if resize && m.looks(o, n, ino, s.Size, out) {
			return
		}
		if s.Valid&fuseproto.AttrMode != 0 {
			b.Mode = a.Mode&meta.ModeType | uint64(s.Mode)&^meta.ModeType
		}
		if killsPrivs(o, &a) {
			b.Mode = privsKept(o, b.Mode, a.GID)
		}
		if s.Valid&fuseproto.AttrMode != 0 || b.Mode != a.Mode {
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
		case o.req.Opcode == fuseproto.OpFallocate:
			// Its answer brings the kernel no attributes, so one set back could be the one the kernel holds.
			b.Mtime = meta.Mtime(a.Mtime, o.now, n.kept())
		case s.Valid&fuseproto.AttrMtimeNow != 0:
			b.Mtime = o.now
		case s.Valid&fuseproto.AttrMtime != 0:
			b.Mtime = setTime(s.Mtime, s.MtimeNsec)
		}
		if s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) != 0 && b.Mtime <= a.Mtime {
			b.SetBacks++
		}
		if b.Mtime != a.Mtime {
			f = append(f, meta.Field{Off: meta.AttrMtime, V: meta.TimeField(b.Mtime)})
		}
		if resize && s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) == 0 {
			b.Mtime = meta.Mtime(a.Mtime, o.now, n.kept())
		}
		o.cuts = resize && b.Size < shown(n).Size
		// Past every ctime the file had, whatever the clock says, as a truncate's drain cuts by it.
		b.Ctime = meta.Ctime(&a, o.now)
		if m.plant.clockCtime {
			b.Ctime = o.now
		}
		o.attr, o.writes = b, n.writes
		if n.since = (claim{}); s.Valid&fuseproto.AttrSize == 0 {
			n.carries(b.Size) // One that sets the size cuts the writes it does not cover.
		}
		o.step = 3
		switch {
		case s.Valid&fuseproto.AttrSize != 0:
			step := trace.FileResize
			if m.cfg.Trace != nil && o.cuts && o.fs.Cuts(&a, b.Size, pending) {
				step = trace.FileTruncate
			}
			m.sent(o, step, ino, s.Size, was)
		case s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) != 0 && a.Mode&meta.ModeType == meta.ModeFile:
			m.sent(o, trace.FileTimes, ino, b.Size, a.Size)
		}
		switch {
		case o.trunc:
			if o.cuts {
				o.fs.Truncate(ino, &a, &o.attr, pending)
			} else {
				o.fs.SetAttr(ino, &a, &o.attr, nil)
			}
			m.build(o, o.fs.Names(ino, &o.attr), out)
		case a.Mode&meta.ModeType == meta.ModeDir:
			m.build(o, o.fs.SetDirAttr(ino, n.parent, o.now, f...), out)
		case o.cuts:
			m.build(o, o.fs.Truncate(ino, &a, &o.attr, pending), out)
		default:
			m.build(o, m.extend(o, ino, &a, &o.attr), out)
		}
	case -1:
		if o.carry && o.foreign() {
			m.unanswered(o, trace.FileUnanswered)
			s.Valid &= fuseproto.AttrMtime | fuseproto.AttrMtimeNow
			m.recommit(o, out)
			return
		}
		// By what was sent: the end of the node's session may have dropped the writes it cut since, and its purge is pending all the same.
		// A cut another process sent came before every write this one acknowledged (byAnother).
		cut := (!o.foreign() || m.plant.replayCuts) && o.cuts && o.attr.Size == s.Size && (!m.plant.cutAsShown || s.Size < shown(n).Size)
		m.stored(n, &o.attr)
		if s.Valid&(fuseproto.AttrMtime|fuseproto.AttrMtimeNow) != 0 && o.req.Opcode != fuseproto.OpFallocate {
			n.reported, n.hidden, n.owed, n.unknown = 0, false, false, false
		}
		if cut {
			if n.since.written > s.Size {
				n.since = claim{} // It cut a write counted meanwhile, so that came before it.
			}
			n.cutTo(s.Size)
			m.keep(n)
			n.others, n.lowered = min(n.others, s.Size), m.seq
		}
		if s.Valid&fuseproto.AttrSize != 0 && !m.plant.truncKeepsClaim {
			m.sizeStored(n)
		}
		if s.Valid&fuseproto.AttrSize != 0 && o.attr.Size == 0 && !m.mayBeUndoing(o) {
			m.lossGone(ino)
		}
		if o.carry {
			m.committed(o, n)
		}
		m.answered(o, timesOrSize(s), o.attr.Size)
		switch {
		case o.trunc && o.replayed:
			// Another node may have written the file since the truncate the record answers for.
			o.trunc = false
			m.readLeft(o, ino, out)
			return
		case o.req.Opcode == fuseproto.OpFallocate:
			m.empty(o, out)
			return
		}
		if !m.showable(o, ino, out) {
			return
		}
		fallthrough
	case stepShown:
		if o.unheard {
			o.trunc, o.step = false, createRegistered
			m.opening(o, ino, out)
			return
		}
		if o.trunc {
			m.handOut(o, n, ino, true, out)
			return
		}
		m.attrSet(o, n, ino, out)
	}
}

// attrSet answers o, a SETATTR of ino, with the attributes n shows.
func (m *Machine) attrSet(o *op, n *node, ino uint64, out *Output) {
	a := shown(n)
	var valid timeout
	if a.Mode&meta.ModeType == meta.ModeFile {
		// The kernel takes this mtime without dropping pages (fuse_do_setattr), which may predate
		// another node's commit: shown 1 ns short with no timeout, the next fetch's mtime differs
		// and drops them, so the lock's next holder reads that commit.
		a.Mtime--
		n.size, n.told, n.mtime, n.top, n.unknown = a.Size, a.Size, a.Mtime, a.Mtime, false
		if !m.plant.setattrKeepsSeen {
			n.seen = meta.Attr{}
		}
	} else {
		_, valid = m.timeouts(ino, a.Mode)
	}
	fa := fuseAttr(ino, &a)
	out.Replies = fuseproto.AppendAttr(out.Replies, o.req.Unique, valid.sec, valid.nsec, &fa)
	m.end(o, out)
}

// errResend reports a Txn answer that promises nothing about whether it applied, so it goes again.
func errResend(err error) bool {
	return errors.Is(err, raft.ErrProposalDropped) || errors.Is(err, meta.ErrOverloaded)
}
