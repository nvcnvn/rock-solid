package fsclient

import (
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// fetch reads ino's attributes into slot 0 with the heads of its first xattrs, and a directory's
// parent into slot 1.
func (m *Machine) fetch(o *op, ino uint64, dir bool, out *Output) {
	start := len(o.vbuf)
	o.vbuf = m.key(o.vbuf, ino, meta.InodeAttr, nil)
	k := o.vbuf[start:len(o.vbuf):len(o.vbuf)]
	o.vbuf, o.scan = m.bound(o.vbuf, ino, meta.InodeTarget), o.scan[:0]
	out.Reads = append(out.Reads, Read{Token: m.token(o, attrSlot, waitRead), Start: k, End: o.vbuf[start+len(k) : len(o.vbuf) : len(o.vbuf)], Limit: 1 + xattrsCached})
	if dir && ino != meta.RootInode {
		m.get(o, 1, ino, meta.InodeParent, nil, out)
	}
	o.fetch = m.seq
}

// opening reads ino's attributes as fetch does, and registers the mount's open of it at its owner
// under o's session.
func (m *Machine) opening(o *op, ino uint64, out *Output) {
	m.asks(o, ino)
	m.fetch(o, ino, false, out)
	m.reg(meta.RegOpen, o.session, out)
	o.registers = ino
}

// unregister closes at its owner the file whose open o asked for and has no handle of, as the owner may have
// registered it: left there, it would keep an unlinked file's space until the session ends.
func (m *Machine) unregister(o *op, out *Output) {
	ino := o.registers
	if o.registers = 0; ino == 0 || o.session != m.cfg.Session || m.plant.failedOpenLeft {
		return
	}
	c := m.newOp()
	c.req.Opcode, c.req.NodeID = opUnopen, ino
	m.run(c, out)
}

// unopen sends unregister's close, in its turn among the file's opens and closes, unless the mount has the file open by then.
func (m *Machine) unopen(o *op, out *Output) {
	ino := o.req.NodeID
	n := m.node(ino)
	if o.step == 0 {
		if !m.lock(o, n) {
			return
		}
		if o.session == m.cfg.Session && m.opens(n) == 0 {
			m.get(o, 0, ino, meta.InodeAttr, nil, out)
			m.reg(meta.RegRelease, o.session, out)
			o.step = 1
			return
		}
	}
	m.end(o, out)
	m.drop(ino, n)
}

// reg makes the Read just sent an open or a release of the file by this mount under session.
func (m *Machine) reg(reg byte, session uint64, out *Output) {
	if m.plant.noRegister && reg == meta.RegOpen {
		return
	}
	rd := &out.Reads[len(out.Reads)-1]
	rd.Reg, rd.Session, rd.Mount = reg, session, m.cfg.Mount
}

// Reclaim appends to dst each inode the mount has open under its session, which a new owner's
// re-registration names, and makes each open and CREATE in flight register again once answered,
// since an owner that has since failed may have answered it.
func (m *Machine) Reclaim(dst []uint64) []uint64 {
	for _, o := range m.ops {
		ino := o.req.NodeID
		if o.req.Opcode == fuseproto.OpCreate {
			ino = o.child
		}
		if n := m.nodes[ino]; n != nil && (o.req.Opcode == fuseproto.OpOpen || o.req.Opcode == fuseproto.OpCreate) && !m.plant.handOutFirst {
			m.change(n)
			o.unheard = o.unheard || o.trunc
		}
	}
	return append(dst, m.held...)
}

// opens is n's handles opened under the mount's session; those of a session it has left fail, and
// their opens close at the owner once that session's fence is acknowledged.
func (m *Machine) opens(n *node) int {
	if n.sess != m.cfg.Session {
		return 0
	}
	return n.opens
}

// unregistered reports a file its owner took no open of: one with no link that this mount does not
// have open already.
func (m *Machine) unregistered(n *node) bool { return n.attr.Nlink == 0 && m.opens(n) == 0 }

// fenced reports a request on a handle opened under a session the mount has left, a GETATTR or
// SETATTR of one included, which fails EIO: the owner no longer counts that open, so an orphan may
// be freed under it.
func (m *Machine) fenced(r *fuseproto.Request) bool {
	fh := r.Fh
	switch r.Opcode {
	case fuseproto.OpGetattr:
		if r.OpFlags&fuseproto.GetattrFh == 0 {
			return false
		}
	case fuseproto.OpSetattr:
		if r.Setattr.Valid&fuseproto.AttrFh == 0 {
			return false
		}
		fh = r.Setattr.Fh
	case fuseproto.OpRead, fuseproto.OpWrite, fuseproto.OpFlush, fuseproto.OpFsync, fuseproto.OpGetlk, fuseproto.OpSetlk, fuseproto.OpSetlkw,
		fuseproto.OpFallocate, fuseproto.OpLseek, fuseproto.OpCopyFileRange:
	default:
		return false
	}
	h := m.handles[fh]
	return h != nil && h.session != m.cfg.Session && !m.plant.fencedServed
}

// stale reports attributes of ino that o fetched before the machine read a later request for the
// inode, or a later LOOKUP that has not yet read its entry and so may name it: the kernel drops
// the reply to a request sent before the inode's attributes last changed, so a reply of older
// attributes written after a later request was sent would land and the fresh one be dropped.
func (m *Machine) stale(o *op, ino uint64) bool {
	if m.plant.staleKept {
		return false
	}
	if o.step == stepShown {
		return m.ran > o.fetch || m.overtaken(ino, o.fetch)
	}
	return m.older(o, ino) || m.node(ino).last > o.fetch || m.looking(o.fetch)
}

// looking reports a LOOKUP read after seq that has not yet read its entry, and so may name any inode.
func (m *Machine) looking(seq uint64) bool {
	return slices.ContainsFunc(m.ops, func(p *op) bool { return p.req.Opcode == fuseproto.OpLookup && !p.resolved && p.seq > seq })
}

// overtaken reports a request read after seq that waits for ino's attributes.
func (m *Machine) overtaken(ino, seq uint64) bool {
	return slices.ContainsFunc(m.ops, func(p *op) bool {
		i, _ := attrWait(p)
		return i == ino && p.seq > seq
	})
}

// showable reports whether o, whose Txn landed or needs none (undone), may answer with the attributes held of ino. The kernel
// takes those of a SETATTR, LINK or CREATE unchecked, and then drops the answers to the attribute requests
// it sent before, so beside a later one, or in a lapse, o first reads them again (stepShown), as current
// has a LOOKUP do. It counts only requests that wait for ino's attributes: they take one fetch together,
// where a file's READs could keep o from ever answering. It lets go of the inode meanwhile, as its change is
// stored and an owner's drain must not wait for a lapse to end; a CREATE keeps it for the open it registered.
func (m *Machine) showable(o *op, ino uint64, out *Output) bool {
	if m.left > 0 && !m.overtaken(ino, o.seq) {
		return true
	}
	o.left, o.step = ino, stepShown
	m.fetch(o, ino, false, out)
	if !o.trunc {
		m.unhold(o, ino, out)
	}
	return false
}

// tookShown takes what showable read, and reports whether o goes on to its answer. The change landed, so a
// file since gone, or a Read that failed, leaves o the attributes held, or those its change left when a RELEASE
// of a fenced handle had the mount forget the file meanwhile, as a successor never counted the kernel's lookups.
func (m *Machine) tookShown(o *op, out *Output) bool {
	if o.errno != 0 {
		o.errno, o.cause, o.got[0] = 0, causeOther, got{}
	} else if !m.current(o, out) {
		return false
	} else if _, ok := m.took(o, o.left); ok {
		return true
	}
	if n := m.node(o.left); n.attr.Mode == 0 {
		n.attr = o.attr
	}
	return true
}

// landedEntry is the entry of ino, a file there before o, whose Txn landed. Its attributes get no timeout
// beside a later LOOKUP that may name ino, whose answer the kernel drops, or when showable's read failed: the
// next stat or read asks again.
func (m *Machine) landedEntry(o *op, ino uint64, a *meta.Attr) fuseproto.Entry {
	e := m.entry(ino, a)
	if m.looking(o.seq) || o.step == stepShown && !o.got[0].ok {
		e.AttrValid, e.AttrValidNsec = 0, 0
	}
	return e
}

// madeEntry is the entry of ino, which o made. Its attributes get no timeout beside a later request that waits for
// them, as the LOOKUP of a name another node gave the file since: the kernel drops that one's answer, which may show
// a write of that node's.
func (m *Machine) madeEntry(o *op, ino uint64, a *meta.Attr) fuseproto.Entry {
	e := m.entry(ino, a)
	if m.overtaken(ino, o.seq) {
		e.AttrValid, e.AttrValidNsec = 0, 0
	}
	return e
}

// current reports whether o, which attrWait names, with its fetch answered, may answer with the
// attributes it fetched. It first hands them to the requests riding on an earlier fetch of the
// same attributes. When they are stale, o waits for another's fetch of them sent after its own, or
// fetches them again. A file other requests keep coming for has no round trip free of them, so
// its attribute requests wait for one fetch together rather than each for its own, and a waiting
// one cannot be overtaken forever. When they are current, o and its riders answer latest-sent
// first: the riders sent after o answer here, before o, and the rest after o's reply. The kernel
// drops an attribute answer with every one sent before it (attr_version), and a reader whose
// answer it drops reads on from its cache, so the answer it takes must have dropped the pages by
// then. Only a SETATTR of the size answers before them all: until its answer the kernel takes no
// attributes of the file (FUSE_I_SIZE_UNSTABLE). While the session lease has lapsed o waits, parked,
// for Leased, which fetches again: the mount holds the requests read since (Mount.Request), which
// stale does not see, and an answer from before the lapse would have the kernel drop theirs.
func (m *Machine) current(o *op, out *Output) bool {
	if m.lapsed(o) {
		return false
	}
	ino, dir := attrWait(o)
	m.share(o, ino, dir)
	if !m.stale(o, ino) {
		if !resizes(o) {
			m.runWoken(o.seq, out)
		}
		return true
	}
	o.rides = m.sharer(o, ino, dir)
	if !o.rides {
		m.fetch(o, ino, dir, out)
	}
	m.runWoken(0, out)
	return false
}

// lapsed parks o for Leased while the session lease is out, and reports whether it did.
func (m *Machine) lapsed(o *op) bool {
	if m.left > 0 || m.plant.lapsedAttrs {
		return false
	}
	m.parked = append(m.parked, o)
	return true
}

// attrWait is the inode whose attributes o waits for to answer a LOOKUP or GETATTR, or a request whose
// Txn landed (showable), and whether as a directory, which reads its parent too; 0 for any other.
func attrWait(o *op) (uint64, bool) {
	switch {
	case o.req.Opcode == fuseproto.OpLookup && o.step == 2:
		return o.child, o.mode == meta.ModeDir
	case (o.req.Opcode == fuseproto.OpGetattr || o.req.Opcode == fuseproto.OpStatx) && o.step == 1:
		return o.req.NodeID, false
	case o.step == stepShown:
		return o.left, false
	}
	return 0, false
}

// sharer reports another request whose fetch of ino's attributes, sent after o's, is out.
func (m *Machine) sharer(o *op, ino uint64, dir bool) bool {
	for _, p := range m.ops {
		if i, d := attrWait(p); p != o && !p.rides && p.pending > 0 && i == ino && d == dir && p.fetch > o.fetch {
			return true
		}
	}
	return false
}

// share gives the requests riding on ino's attributes o's answer, fetched after theirs, to run
// with at the next runWoken.
func (m *Machine) share(o *op, ino uint64, dir bool) {
	for _, p := range m.ops {
		if i, d := attrWait(p); !p.rides || i != ino || d != dir || p.fetch >= o.fetch {
			continue
		}
		p.rides, p.woken, p.fetch, p.scan = false, true, o.fetch, p.scan[:0]
		for s := range 2 {
			if s == 1 && !dir {
				break
			}
			p.got[s] = got{}
			if o.got[s].ok {
				start := len(p.vbuf)
				p.vbuf = append(p.vbuf, o.got[s].v...)
				p.got[s] = got{p.vbuf[start:len(p.vbuf):len(p.vbuf)], true}
			}
		}
		for _, kv := range o.scan {
			start := len(p.vbuf)
			p.vbuf = append(append(p.vbuf, kv.Key...), kv.Value...)
			p.scan = append(p.scan, meta.KV{Key: p.vbuf[start : start+len(kv.Key)], Value: p.vbuf[start+len(kv.Key) : len(p.vbuf)]})
		}
	}
}

// unride wakes the requests riding on ino's attributes that no fetch sent after theirs is left
// to answer, as when the request that sent it failed, so they fetch again.
func (m *Machine) unride(ino uint64, dir bool, out *Output) {
	for _, p := range m.ops {
		if i, d := attrWait(p); p.rides && i == ino && d == dir && !m.sharer(p, ino, dir) {
			p.rides, p.woken = false, true
		}
	}
	m.runWoken(0, out)
}

func resizes(o *op) bool {
	return o.req.Opcode == fuseproto.OpSetattr && o.req.Setattr.Valid&fuseproto.AttrSize != 0
}

// runWoken runs the requests share or unride woke that the machine read after request seq, or that set
// the size, each once. Each that answers runs those read after it first, so they answer latest-read first.
func (m *Machine) runWoken(seq uint64, out *Output) {
	for i := 0; i < len(m.ops); {
		if p := m.ops[i]; p.woken && (p.seq > seq || resizes(p)) {
			p.woken = false
			m.run(p, out)
			i = 0
			continue
		}
		i++
	}
}

// older reports attributes of ino that o fetched before the machine last changed them, which
// may predate that change, or before the session lease last ran again, which may predate a close
// on another node that the kernel, holding no timeout past the lease, must see.
func (m *Machine) older(o *op, ino uint64) bool { return max(m.node(ino).changed, m.ran) > o.fetch }

// newer reports held a later state of a file's attributes than a. Every change of a file moves its
// ctime but a Touch and an Extend, which leave it or move it on, and those move its mtime, size or
// allocation up alone, or shrink its hole: only a change that moves the ctime takes one back. The mtime
// comes last, as a raise's answer may leave the held one below the stored one. A change that moved the
// ctime and is known only in part, as a rename, is never put in the held attributes, or they would pass
// for later than states that came after them.
func newer(held, a *meta.Attr) bool {
	return cmp.Or(cmp.Compare(held.Ctime, a.Ctime), cmp.Compare(held.Size, a.Size), cmp.Compare(held.AllocEnd, a.AllocEnd), cmp.Compare(a.HoleHi-a.HoleLo, held.HoleHi-held.HoleLo), cmp.Compare(held.Mtime, a.Mtime)) > 0
}

// took decodes the attributes fetch read for ino into its node; false when the inode is gone. Of two
// reads in flight at once either may be served first, whichever was sent first, so an answer older
// than the attributes the node took meanwhile leaves those, and o goes on with them. One sent since
// the node last took any is stored whatever it says, as the times the machine works out for its own
// changes of a directory may run ahead of the stored ones.
func (m *Machine) took(o *op, ino uint64) (*node, bool) {
	if !o.got[0].ok || meta.DecodeAttr(o.got[0].v, &o.attr) != nil {
		return nil, false
	}
	n := m.node(ino)
	n.refetch = n.refetch && m.older(o, ino)
	if o.fetch < n.taken && newer(&n.attr, &o.attr) && !m.plant.lateReadTaken {
		o.attr = n.attr
		return n, true
	}
	m.seq++
	n.taken = m.seq
	m.take(n, &o.attr, &o.attr, cmp.Or(o.now, int64(m.tick)))
	n.xbuf, n.xattrs = n.xbuf[:0], n.xattrs[:0]
	for _, kv := range o.scan {
		start := len(n.xbuf)
		n.xbuf = append(append(n.xbuf, kv.Key...), kv.Value...)
		n.xattrs = append(n.xattrs, meta.KV{Key: n.xbuf[start : start+len(kv.Key)], Value: n.xbuf[start+len(kv.Key) : len(n.xbuf)]})
	}
	n.xUntil, n.xall = m.tick+m.cacheFor(), len(o.scan) < xattrsCached
	if o.got[1].ok {
		if p, err := meta.DecodeParent(o.got[1].v); err == nil {
			n.parent = p
		}
	}
	return n, true
}

// shown is the attributes the kernel is given for n: its size counts the node's own writes not yet
// committed, its mtime one reported past the stored one, but to reads alone.
func shown(n *node) meta.Attr {
	a := n.attr
	a.Size = max(a.Size, n.written)
	if !n.hidden && n.reported != 0 {
		a.Mtime = max(a.Mtime, n.reported)
	}
	a.Ctime = max(a.Ctime, a.Mtime)
	return a
}

// lower lowers n's writes no commit carries to at most size, dropping the kernel's attributes of
// ino when that lowers the size it was shown: the kernel cuts its size at a READ answered short of
// it, and then discards the answer to a LOOKUP it sent before, which may bring a size another
// node's close committed.
func lower(n *node, ino, size uint64, out *Output) {
	if n.written > max(n.attr.Size, size) {
		out.Replies = fuseproto.AppendInvalInode(out.Replies, ino, -1, 0)
	}
	n.cutTo(size)
}

// lookup answers LOOKUP: of a name, or of "." and ".." at a node ID, by which the kernel opens a file
// handle whose inode it no longer holds (fuse_get_dentry, fs/fuse/inode.c). The ID then comes from
// the handle's holder, so it may name a deleted file, or none a volume can have.
func (m *Machine) lookup(o *op, out *Output) {
	dir, self, up := o.req.NodeID, string(o.req.Name) == ".", string(o.req.Name) == ".."
	switch o.step {
	case 0:
		switch {
		case len(o.req.Name) > NameMax:
			m.fail(o, ENAMETOOLONG, out)
			return
		case (self || up) && dir<<(64-meta.SeqBits) == 0:
			m.fail(o, ENOENT, out)
			return
		case self || up && dir == meta.RootInode:
			m.resolved(o, dir, 0, out)
			return
		case up:
			m.get(o, 0, dir, meta.InodeParent, nil, out)
		default:
			m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		}
		o.step = 1
	case 1:
		if !o.got[0].ok {
			m.fail(o, ENOENT, out)
			return
		}
		child, mode, err := meta.DecodeEntry(o.got[0].v)
		if up {
			child, err = meta.DecodeParent(o.got[0].v)
		}
		if err != nil {
			m.fail(o, EIO, out)
			return
		}
		m.resolved(o, child, mode, out)
	case 2:
		if !m.current(o, out) {
			return
		}
		n, ok := m.took(o, o.child)
		if self && (!ok || m.unregistered(n)) {
			errno := ENOENT
			if !ok && o.got[0].ok {
				errno = EIO
			}
			m.fail(o, errno, out)
			m.drop(dir, m.node(dir))
			return
		}
		if !ok {
			o.step, o.resolved = 0, false
			m.run(o, out)
			return
		}
		n.lookups++
		m.showWrites(n)
		l := &m.looked
		l.dir, l.child, l.mode, l.until = o.req.NodeID, o.child, o.mode, m.tick+m.cacheFor()
		l.name = append(l.name[:0], o.req.Name...)
		a := shown(n)
		e := m.entry(o.child, &a)
		m.attrsAnswered(o, o.child)
		out.Replies = fuseproto.AppendEntry(out.Replies, o.req.Unique, &e)
		m.end(o, out)
	}
}

// resolved fetches the attributes LOOKUP o answers with, once it knows which inode it names.
func (m *Machine) resolved(o *op, child, mode uint64, out *Output) {
	o.child, o.mode, o.resolved = child, mode, true
	n := m.node(child)
	n.last = max(n.last, o.seq)
	m.fetch(o, child, mode == meta.ModeDir, out)
	o.step = 2
}

func (m *Machine) getattr(o *op, out *Output) {
	ino := o.req.NodeID
	if n := m.nodes[ino]; n != nil && revalidation(&o.req, ino) && o.req.Unique&^fuseproto.UniqueResend <= n.attrLost {
		m.failFor(o, causeSuspend, EIO, out)
		return
	}
	if revalidation(&o.req, ino) {
		if e := m.sizeless(ino, o.req.Fh); e != 0 {
			m.failFor(o, causeLost, e, out)
			return
		}
	}
	if o.step == 0 {
		m.fetch(o, ino, false, out)
		if o.req.Opcode == fuseproto.OpStatx && o.req.StatxMask&fuseproto.StatxBtime != 0 {
			m.get(o, birthSlot, ino, meta.InodeBirth, nil, out)
		}
		o.step = 1
		return
	}
	if !m.current(o, out) {
		return
	}
	var a meta.Attr
	var valid timeout
	var kept bool
	var born fuseproto.Time
	n, ok := m.took(o, ino)
	switch {
	case ok:
		if !revalidation(&o.req, ino) {
			m.showWrites(n)
		}
		a = shown(n)
		if revalidation(&o.req, ino) {
			n.revalidated(m.handles[o.req.Fh], &a)
			if kept = m.keeps(n) && a.Mtime != n.mtime; kept {
				a.Mtime = n.mtime
			}
		} else if n.owed && m.lockHeld(ino) && !m.plant.statUnderLockStored {
			m.statted(n, &a)
		}
		m.dropping(n, &a, 0)
		if _, valid = m.timeouts(ino, a.Mode); kept {
			valid = timeout{}
		}
	case removedDir(m.nodes[ino], o):
		a = m.nodes[ino].attr
		a.Nlink = 0
	default:
		m.fail(o, ENOENT, out)
		return
	}
	m.attrsAnswered(o, ino)
	fa := fuseAttr(ino, &a)
	if o.req.Opcode == fuseproto.OpStatx {
		out.Replies = fuseproto.AppendStatx(out.Replies, o.req.Unique, valid.sec, valid.nsec, &fa, birth(o, &born))
	} else {
		out.Replies = fuseproto.AppendAttr(out.Replies, o.req.Unique, valid.sec, valid.nsec, &fa)
	}
	m.end(o, out)
}

// birthSlot is the slot a STATX reads its inode's birth time into, one share leaves alone: the time
// never changes, so a STATX that takes another's fetch keeps its own read of it.
const birthSlot = 2

// birth puts the birth time o read in t and returns it, nil for a request that asked for none or an
// inode that has none.
func birth(o *op, t *fuseproto.Time) *fuseproto.Time {
	at, err := meta.DecodeBirth(o.got[birthSlot].v)
	if !o.got[birthSlot].ok || err != nil {
		return nil
	}
	t.Sec, t.Nsec = split(at)
	return t
}

// removedDir reports a directory the kernel holds, which o found gone: an rmdir or a rename
// over it removed every key of it at once, as it was empty, where a file's attributes stay until
// its last close. The kernel asks for its attributes only through a reference that outlived its
// name, such as an open descriptor or a working directory, which Linux answers with no links.
func removedDir(n *node, o *op) bool {
	return n != nil && n.lookups > 0 && n.attr.Mode&meta.ModeType == meta.ModeDir && !o.got[0].ok
}

// open answers with the owner's current attributes in the node, and without keep_cache when
// they changed since the node's last open, so the kernel drops pages a change left in place. An
// open of a file unlinked since the kernel looked it up answers ESTALE, on which the kernel walks
// the path again (do_filp_open, fs/namei.c), so open(2) finds what the name holds now; one of
// attributes that do not decode answers EIO, as the walk would find them again.
func (m *Machine) open(o *op, out *Output) {
	ino := o.req.NodeID
	if o.step == 0 {
		if !m.lockOpen(o, m.node(ino)) {
			return
		}
		m.opening(o, ino, out)
		o.step = 1
		return
	}
	if m.older(o, ino) {
		m.opening(o, ino, out)
		return
	}
	n, ok := m.took(o, ino)
	switch {
	case !ok && o.got[0].ok:
		m.fail(o, EIO, out)
		return
	case !ok || m.unregistered(n):
		m.fail(o, ESTALE, out)
		return
	}
	m.handOut(o, n, ino, false, out)
}

// handOut gives o a handle of ino, answering an OPEN, or a CREATE with ino's entry; keep_cache
// only when the attributes are those of the node's previous open and the pages from before them are known gone (returned), as an
// open still dropping them leaves them to this one's reads (issue #681), and direct I/O while the file has
// a loss no FSYNC reported or a handle not told of one (untold). An open registered under a session
// the mount has since left fails EIO, as its handle would.
func (m *Machine) handOut(o *op, n *node, ino uint64, create bool, out *Output) {
	if o.session != m.cfg.Session && !m.plant.handOutStale {
		m.failFor(o, causeSession, EIO, out)
		return
	}
	if n.sess != m.cfg.Session {
		n.sess, n.opens = m.cfg.Session, 0
	}
	o.registers = 0
	var flags uint32
	same := n.opened == n.attr && n.openedAs == n.reported
	if same && (n.emptied || m.plant.keepsAtAnswer) && !create || m.plant.keepsAlways {
		flags = fuseproto.OpenKeepCache
	}
	if m.unreported.of(ino) != nil || m.untold(n, ino) {
		flags |= fuseproto.OpenDirectIO
	}
	if n.lookups == 0 && n.mtime == 0 && !create {
		n.unknown = true // The kernel holds an mtime of a predecessor's, which looked the file up.
	}
	n.dropped = n.dropped || flags&fuseproto.OpenKeepCache == 0 && n.lookups > 0 && n.opened != meta.Attr{}
	if !same {
		n.opened, n.openedAs, n.opening, n.emptied = n.attr, n.reported, o.seq, false
	}
	fh := m.resent(&o.req)
	if fh == 0 {
		if n.opens++; n.opens == 1 {
			m.held = append(m.held, ino)
		}
		fh = m.handle(ino, true)
		h := m.handles[fh]
		h.open, h.readOnly = o.req.Unique&^fuseproto.UniqueResend, o.req.Flags&openWrites == 0 && !m.plant.readersWait
		h.odirect = o.req.Flags&openDirect != 0
		m.owe(h, ino)
		o.opening = 0
		m.note(o, trace.FileOpened, ino, 0)
	}
	if flags&fuseproto.OpenKeepCache == 0 {
		m.handles[fh].empties = n.opening
		if n.owed {
			m.handles[fh].drops = n.hides
		}
	}
	if direct := flags&fuseproto.OpenDirectIO != 0; m.handles[fh].direct != direct {
		m.handles[fh].direct, m.changed = direct, true
	}
	if create {
		n.lookups++
		a := shown(n)
		e := m.entry(ino, &a)
		if o.trunc || o.unheard || o.replayed {
			e = m.landedEntry(o, ino, &a)
		} else if o.step == createRegistered {
			e = m.madeEntry(o, ino, &a)
		}
		out.Replies = fuseproto.AppendCreate(out.Replies, o.req.Unique, &e, fuseproto.Open{Fh: fh, Flags: flags})
	} else {
		out.Replies = fuseproto.AppendOpen(out.Replies, o.req.Unique, fuseproto.Open{Fh: fh, Flags: flags})
	}
	m.end(o, out)
}

// untold reports whether a handle of n, file ino, has a loss to be told of still, or is one of a
// session the mount left whose writes it dropped. The pages a cached handle's READ fills are the
// whole file's, and a read through such a handle takes them without a READ the machine would fail,
// so the bytes before a lost write would read as its data: until each is told or released, a
// handle opened meanwhile reads around the page cache, and a cached one's READ fails EIO.
func (m *Machine) untold(n *node, ino uint64) bool {
	if !n.lossy {
		return false
	}
	for _, fh := range m.files {
		if h := m.handles[fh]; h.ino == ino && (h.lost != 0 || m.unsynced(h) || h.session != m.cfg.Session) {
			return true
		}
	}
	n.lossy = false
	return false
}

// untoldCached reports whether one of the handles untold counts takes the kernel's pages, or may.
func (m *Machine) untoldCached(n *node, ino uint64) bool {
	return m.untold(n, ino) && slices.ContainsFunc(m.files, func(fh uint64) bool {
		h := m.handles[fh]
		return h.ino == ino && (h.session != m.cfg.Session || !h.direct && (h.lost != 0 || m.unsynced(h)))
	})
}

// readdirLimit bounds the entries one READDIRPLUS scans.
const readdirLimit = 1024

// readdir answers READDIRPLUS with "." and ".." first, as Linux file systems list them, then the
// directory's names and types, each with node ID 0, which the kernel takes as a name whose
// attributes it must look up: so `ls -l` sends a LOOKUP per name, as a regular file's entry timeout
// of 0 makes it do anyway, and a directory listing costs one scan. ".." names the parent, read when
// the node holds none, or the directory itself at the root and once the directory is gone.
func (m *Machine) readdir(o *op, out *Output) {
	h := m.handles[o.req.Fh]
	if h == nil {
		m.fail(o, EINVAL, out)
		return
	}
	dir := o.req.NodeID
	skip, resume := o.req.Offset-min(o.req.Offset, 2), o.req.Offset >= h.count && len(h.last) > 0
	if resume {
		skip = o.req.Offset - h.count
	}
	if o.step == 0 {
		if resume {
			o.vbuf = append(m.key(o.vbuf, dir, meta.InodeEntry, h.last), 0)
		} else {
			o.vbuf = m.bound(o.vbuf, dir, meta.InodeEntry)
		}
		start := len(o.vbuf)
		o.vbuf = m.bound(o.vbuf, dir, meta.InodeEntry+1)
		limit := min(readdirLimit, int(min(skip, readdirLimit))+int(o.req.Size)/fuseproto.DirentPlusSize(1)+1)
		out.Reads = append(out.Reads, Read{Token: m.token(o, -1, waitRead), Start: o.vbuf[:start:start], End: o.vbuf[start:], Limit: limit})
		if o.req.Offset < 2 {
			m.up(o, dir, out)
		}
		o.step = 1
		return
	}
	if o.req.Offset < 2 {
		m.gotUp(o, dir)
	}
	if skip >= uint64(len(o.scan)) && len(o.scan) == readdirLimit && skipped(h, o.scan, resume) {
		o.vbuf, o.scan, o.step = o.vbuf[:0], o.scan[:0], 0
		m.readdir(o, out)
		return
	}
	count := o.req.Offset
	o.reply = append(o.reply[:0], make([]byte, fuseproto.OutHeaderSize)...)
	for ; count < 2; count++ {
		ino := dir
		if n := m.nodes[dir]; count == 1 && n != nil && n.parent != 0 {
			ino = n.parent
		}
		name := ".."[:count+1]
		if len(o.reply)-fuseproto.OutHeaderSize+fuseproto.DirentPlusSize(len(name)) > int(o.req.Size) {
			break
		}
		e := fuseproto.Entry{Attr: fuseproto.Attr{Ino: ino}}
		o.reply = fuseproto.AppendDirentPlus(o.reply, &e, count+1, uint32(meta.ModeDir>>12), []byte(name))
		h.last = h.last[:0]
	}
	for i, kv := range o.scan {
		if uint64(i) < skip {
			continue
		}
		var k meta.Key
		child, mode, err := meta.DecodeEntry(kv.Value)
		if err != nil || meta.DecodeKey(kv.Key, &k) != nil {
			continue
		}
		if len(o.reply)-fuseproto.OutHeaderSize+fuseproto.DirentPlusSize(len(k.Name)) > int(o.req.Size) {
			break
		}
		count++
		e := fuseproto.Entry{Attr: fuseproto.Attr{Ino: child}}
		o.reply = fuseproto.AppendDirentPlus(o.reply, &e, count, uint32(mode>>12), k.Name)
		h.last = append(h.last[:0], k.Name...)
	}
	if count > o.req.Offset {
		h.count = count
	}
	fuseproto.PutDataReply(o.reply, o.req.Unique)
	out.Replies = append(out.Replies, o.reply...)
	m.end(o, out)
}

// skipped moves directory handle h past the entries of scan, all skipped on the way to a seek's
// offset, so the next scan starts after them; false when the last entry's key does not decode.
func skipped(h *handle, scan []meta.KV, resume bool) bool {
	var k meta.Key
	if meta.DecodeKey(scan[len(scan)-1].Key, &k) != nil {
		return false
	}
	if !resume {
		h.count = 2
	}
	h.count += uint64(len(scan))
	h.last = append(h.last[:0], k.Name...)
	return true
}

// timeouts are the cache times of an entry and the attributes of ino, of mode, none reaching past
// the session lease, and those of a file whose size fails (sizeless) none: the kernel would take
// the size from them without a GETATTR to fail.
func (m *Machine) timeouts(ino, mode uint64) (entry, attr timeout) {
	t := m.cacheFor()
	if m.node(ino).owed || m.unreported.of(ino) != nil || m.untold(m.node(ino), ino) {
		t = 0
	}
	a := timeout{uint64(t) / 1_000_000, uint32(uint64(t)%1_000_000) * 1000}
	if t > 0 {
		m.node(ino).given = m.seq
	}
	if mode&meta.ModeType == meta.ModeFile && !m.plant.entryCached {
		return timeout{}, a
	}
	return a, a
}

// cacheFor is how long the kernel may cache what a reply gives now, and the machine an inode's xattrs read now.
func (m *Machine) cacheFor() core.Tick {
	if m.cfg.Strict {
		return 0
	}
	if m.plant.attrPastLease {
		return cacheTime
	}
	return min(cacheTime, remaining(m.left*bootSlowest/1000, leaseSlack))
}

// remaining is the time from now to end, 0 once it passed.
func remaining(end, now core.Tick) core.Tick {
	if end > now {
		return end - now
	}
	return 0
}

// timeout is a cache time as FUSE gives it, in seconds and nanoseconds.
type timeout struct {
	sec  uint64
	nsec uint32
}

// cacheTime is an entry's and attributes' cache time, and leaseSlack what a timeout keeps from
// the lease's end, which the timeout counts from the pass's clock reading: the kernel rounds it up
// to a whole jiffy and trusts it through that jiffy, so up to two ticks past it, 20 ms at the
// lowest HZ. The kernel counts it from when the requesting thread wakes after the reply, which
// scheduling delay or a CFS quota can put up to 100 ms later; no constant here bounds that, the
// 1 s core.ResumeThreshold the session's holder takes off the lease absorbs it. bootSlowest, in
// thousandths, is the slowest CLOCK_BOOTTIME runs against CLOCK_MONOTONIC_RAW, which a time daemon
// slews at most 22.6% slow: the lease's time left counts the raw clock's ticks as boot ticks when
// that clock ends it first, and the kernel counts a timeout in jiffies, at CLOCK_BOOTTIME's slewed rate.
const (
	cacheTime   core.Tick = 1_000_000
	leaseSlack  core.Tick = 25_000
	bootSlowest core.Tick = 774
)

func split(t int64) (uint64, uint32) {
	s, ns := t/1e9, t%1e9
	if ns < 0 {
		s, ns = s-1, ns+1e9
	}
	return uint64(s), uint32(ns)
}

func fuseAttr(ino uint64, a *meta.Attr) fuseproto.Attr {
	f := fuseproto.Attr{Ino: ino, Size: a.Size, Blocks: (a.Size + 511) / 512, Mode: uint32(a.Mode), Nlink: uint32(a.Nlink), UID: uint32(a.UID), GID: uint32(a.GID), Blksize: core.BlockSize}
	switch {
	case device(a.Mode):
		f.Size, f.Blocks, f.Rdev = 0, 0, uint32(a.Size)
	case a.Mode&meta.ModeType == meta.ModeFile:
		end := min(a.Size, a.AllocEnd*core.ChunkSize)
		f.Blocks = (end - (min(a.HoleHi*core.ChunkSize, end) - min(a.HoleLo*core.ChunkSize, end)) + 511) / 512
	}
	f.Atime, f.AtimeNsec = split(a.Atime)
	f.Mtime, f.MtimeNsec = split(a.Mtime)
	f.Ctime, f.CtimeNsec = split(a.Ctime)
	return f
}

// entry is ino's entry with attributes a, given to the kernel after the request's lookup counted.
// The generation, which a file handle carries beside the ID, is the volume's: IDs are never reused
// within a volume, but every volume numbers its first files alike. The kernel wants the root's to be
// 0, and one that changes under an inode it holds makes the inode bad (fuse_iget, fs/fuse/inode.c).
func (m *Machine) entry(ino uint64, a *meta.Attr) fuseproto.Entry {
	m.dropping(m.node(ino), a, 1)
	ev, av := m.timeouts(ino, a.Mode)
	var gen uint64
	if m.cfg.Exported && ino != meta.RootInode {
		gen = uint64(m.cfg.Volume)
	}
	return fuseproto.Entry{NodeID: ino, Generation: gen, EntryValid: ev.sec, EntryValidNsec: ev.nsec, AttrValid: av.sec, AttrValidNsec: av.nsec, Attr: fuseAttr(ino, a)}
}

// revalidation reports a GETATTR or STATX of ino through a handle (FUSE_GETATTR_FH): a read's or
// lseek's, whose caller goes on with what the kernel holds, where a stat copies the answer to its
// caller whether the kernel takes it or not (fuse_do_getattr, fuse_do_statx).
func revalidation(r *fuseproto.Request, ino uint64) bool {
	return (r.Opcode == fuseproto.OpGetattr || r.Opcode == fuseproto.OpStatx) && r.OpFlags&fuseproto.GetattrFh != 0 && r.NodeID == ino
}

// asksAttr reports an attribute request for ino in hand, its unique past queued, that the kernel sent
// with no attributes of ino given with a timeout since: it found the ones it held expired, and holds
// no newer. A resent request does not count: the predecessor that read it may have given ino's
// attributes since, which only it knew; nor does one from before the node the machine holds of ino.
func (m *Machine) asksAttr(ino, queued uint64) bool {
	n := m.nodes[ino]
	return n != nil && slices.ContainsFunc(m.ops, func(o *op) bool {
		return (o.req.Opcode == fuseproto.OpGetattr || o.req.Opcode == fuseproto.OpStatx) && o.req.NodeID == ino &&
			o.req.Unique > queued && o.req.Unique&fuseproto.UniqueResend == 0 && n.given < o.seq
	})
}

// lostUnique is r's unique without UniqueResend if it revalidates ino's attributes, else 0.
func lostUnique(r *fuseproto.Request, ino uint64) uint64 {
	if !revalidation(r, ino) {
		return 0
	}
	return r.Unique &^ fuseproto.UniqueResend
}

// attrRequest reports whether frame asks for ino's attributes, and the kernel sent it after the last
// attributes a predecessor gave: it neither resent it nor had it queued, unmarked, as the mount
// started. It reads its header's opcode, unique and node ID.
func (g *Mount) attrRequest(frame []byte, ino uint64) bool {
	op, unique := fuseproto.Opcode(binary.LittleEndian.Uint32(frame[4:])), binary.LittleEndian.Uint64(frame[8:])
	return (op == fuseproto.OpGetattr || op == fuseproto.OpStatx) && unique&fuseproto.UniqueResend == 0 && unique > g.queued &&
		binary.LittleEndian.Uint64(frame[16:]) == ino
}

// Resumed takes the node's resume from a stop: the mount drops the kernel's cached attributes of
// every file it gave a handle of, and so its pages once a read finds them changed, since the kernel
// counts its timeouts in jiffies, which stop in a suspend, so it would trust them past the lease.
// It spares a file whose attribute request it holds, read while the lease had lapsed or with no
// attributes of the file given since, as the kernel found those it held expired; a drop would make
// it discard the request's answer and read on with its old size. A request the kernel resent, or
// one a predecessor left unread, spares nothing, as the predecessor may have given the file's
// attributes since. The drop makes the kernel discard the answer of each attribute request sent
// before it, so a read or lseek waiting on one (FUSE_GETATTR_FH) would go on with pages from
// before another node's close: those fail EIO, up to the last one's unique, which the file's
// handles carry to a successor (Handle.AttrLost), written before the drop. A stat's is answered, as
// its caller gets the answer either way. The caller reads the kernel's queue dry first, so that
// every request the kernel sent before the drop is in hand.
func (g *Mount) Resumed(ctx *core.Context, out *MountOutput) {
	if g.slept.Known {
		g.resume = g.since(ctx)
	}
	if g.m == nil || g.plant.keepOnResume {
		return
	}
	g.resume.files = g.dropFiles(out)
}

// dropFiles drops, as Resumed says, the kernel's attributes of each file the mount gave a handle
// of, a fenced handle's too, as the kernel serves its pages all the same.
func (g *Mount) dropFiles(out *MountOutput) (files uint32) {
	g.woke = true
	seen := make(map[uint64]bool, len(g.m.files))
	for _, fh := range g.m.files {
		ino := g.m.handles[fh].ino
		if seen[ino] {
			continue
		}
		seen[ino] = true
		if g.m.asksAttr(ino, g.queued) || slices.ContainsFunc(g.waiting, func(w waitingFrame) bool { return g.attrRequest(w.frame, ino) }) {
			continue
		}
		out.Replies = fuseproto.AppendInvalInode(out.Replies, ino, -1, 0)
		g.m.changed = true
		files++
		var lost uint64
		for _, o := range g.m.ops {
			lost = max(lost, lostUnique(&o.req, ino))
		}
		var r fuseproto.Request
		for _, w := range g.waiting {
			if fuseproto.Decode(w.frame, &r) == nil {
				lost = max(lost, lostUnique(&r, ino))
			}
		}
		if lost != 0 {
			n := g.m.node(ino)
			n.attrLost = max(n.attrLost, lost)
		}
	}
	return files
}

// sleepStep is the least gain of the host's time slept that moves Sleep without a drop: a real
// suspend, not the jitter of reading two clocks.
const sleepStep = core.ResumeThreshold / 100

// wake moves Sleep to the pass's clocks, and reports it, after a drop of the kernel's attributes,
// or once its first take is made after a suspend too short for the loop's Resumed, which owes no
// drop: otherwise short suspends would add up to one a successor drops every file for.
func (g *Mount) wake(ctx *core.Context) bool {
	gain := ctx.Slept - g.slept.Slept
	if !g.woke && (g.m == nil || ctx.Marker != g.slept.Marker || gain < sleepStep || gain >= core.ResumeThreshold) {
		return false
	}
	g.woke = false
	g.slept = Sleep{Slept: ctx.Slept, Marker: ctx.Marker, Known: true}
	return true
}

// bound appends fs/{volume}/{inode}/{tag}, a range bound no key need equal.
func (m *Machine) bound(dst []byte, inode uint64, tag byte) []byte {
	return append(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(append(dst, meta.SpaceFS), m.cfg.Volume), inode), tag)
}

func (m *Machine) key(dst []byte, inode uint64, tag byte, name []byte) []byte {
	k := meta.Key{Space: meta.SpaceFS, Volume: m.cfg.Volume, Inode: inode, Tag: tag, Name: name}
	if tag >= meta.SlotNext {
		k.Inode, k.Name, k.ID = inode>>meta.SeqBits<<meta.SeqBits, nil, inode
	}
	dst, _ = meta.AppendKey(dst, &k)
	return dst
}

// get reads one key into o's slot.
func (m *Machine) get(o *op, slot int, inode uint64, tag byte, name []byte, out *Output) {
	start := len(o.vbuf)
	o.vbuf = m.key(o.vbuf, inode, tag, name)
	m.getAt(o, slot, start, out)
}

// getAt reads the key o.vbuf holds from start into o's slot.
func (m *Machine) getAt(o *op, slot, start int, out *Output) {
	k := o.vbuf[start:len(o.vbuf):len(o.vbuf)]
	o.vbuf = append(append(o.vbuf, k...), 0)
	out.Reads = append(out.Reads, Read{Token: m.token(o, slot, waitRead), Start: k, End: o.vbuf[start+len(k) : len(o.vbuf) : len(o.vbuf)], Limit: 1})
}
