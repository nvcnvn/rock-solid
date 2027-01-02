package fsclient

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// renameClimb is the step of a rename that reads the ancestors of its new parent; maxDepth the
// most it reads before it takes its cached parents for stale and reads every one again, or, on
// that fresh climb, fails.
const (
	renameClimb = 30
	maxDepth    = 4096
)

// rename serves RENAME, within a directory or across two. A directory moved across reads each
// ancestor of its new parent up to the root, the cached parents first, and is refused EINVAL when
// it is one of them; the Txn checks each, so one that moved since sends it again, reading all.
// One that then finds another directory at either name answers ESTALE: the kernel would take the one it looked
// up for moved or removed.
func (m *Machine) rename(o *op, out *Output) {
	dir, to := o.req.NodeID, o.req.NewDir
	switch o.step {
	case 0:
		if len(o.req.NewName) > NameMax {
			m.fail(o, ENAMETOOLONG, out)
			return
		}
		m.get(o, 0, dir, meta.InodeEntry, o.req.Name, out)
		m.get(o, 1, to, meta.InodeEntry, o.req.NewName, out)
		o.step = 1
	case 1:
		src, dst := o.child, o.over
		srcDir, dstDir := src != 0 && o.mode == meta.ModeDir, dst != 0 && o.omode == meta.ModeDir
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
		}
		if srcDir && src != o.child || dstDir && dst != o.over {
			m.fail(o, ESTALE, out)
			return
		}
		if o.over != 0 && o.over != o.child {
			m.get(o, 2, o.over, meta.InodeAttr, nil, out)
		}
		if m.sticky(o, dir) && o.over != o.child {
			m.get(o, 0, o.child, meta.InodeAttr, nil, out)
		}
		o.anc, o.climb, o.waitP, o.step = o.anc[:0], to, false, renameClimb
		if dir == to {
			o.climb = meta.RootInode
		}
		m.run(o, out)
	case renameClimb:
		if !m.ancestors(o, out) {
			return
		}
		r := meta.Rename{SrcDir: dir, DstDir: to, Src: o.req.Name, Dst: o.req.NewName, Child: o.child, ChildMode: o.mode, Over: o.over, Ancestors: o.anc}
		var src meta.Attr
		sticks, replaces, uid := o.over != o.child && m.sticky(o, dir), o.over != 0 && o.over != o.child, uint64(o.req.UID)
		if sticks && !tookAttr(o, 0, &src) || replaces && !tookAttr(o, 2, &o.attr) {
			o.step, o.again = 0, true
			m.run(o, out)
			return
		}
		if sticks && src.UID != uid || replaces && m.sticky(o, to) && o.attr.UID != uid {
			m.fail(o, ESTALE, out)
			return
		}
		if replaces {
			r.OverAttr = &o.attr
		}
		o.step = 3
		err := o.fs.Rename(&r, o.now)
		if errors.Is(err, meta.ErrLoop) {
			m.fail(o, EINVAL, out)
			return
		}
		m.build(o, err, out)
	case -1:
		if o.replayed {
			m.removedBefore(out)
			m.empty(o, out)
			return
		}
		if n := m.nodes[o.over]; o.over != o.child && n != nil && n.attr.Nlink > 0 {
			n.attr.Nlink--
			m.change(n)
		}
		if o.over != 0 && o.over != o.child && o.attr.Nlink == 1 {
			m.nameGone(o.over)
		}
		if n := m.nodes[o.child]; o.child != 0 && o.over != o.child && n != nil {
			if m.plant.ctimeAlone {
				n.attr.Ctime = max(n.attr.Ctime, o.now)
			}
			if o.mode == meta.ModeDir {
				n.parent = to
			}
			m.change(n)
		}
		m.empty(o, out)
	}
}

// ancestors climbs from o.climb towards the root, taking each parent from the cache unless o is
// a retry, else reading it into slot 3; false while a read is out or o was answered or sent again.
// A directory met twice means that a cached parent is from before a move: only a climb that reads them all
// gets out of that circle. A file needs only its new parent's.
func (m *Machine) ancestors(o *op, out *Output) bool {
	if o.waitP {
		o.waitP = false
		p, err := meta.DecodeParent(o.got[3].v)
		if !o.got[3].ok || err != nil {
			m.fail(o, ENOENT, out)
			return false
		}
		if n := m.nodes[o.climb]; n != nil {
			n.parent = p
		}
		o.anc, o.climb = append(o.anc, meta.Ancestor{Dir: o.climb, Parent: p}), p
	}
	for o.climb != meta.RootInode && (o.mode == meta.ModeDir || len(o.anc) == 0) {
		circle := !o.again && slices.ContainsFunc(o.anc, func(a meta.Ancestor) bool { return a.Dir == o.climb })
		if circle || o.climb == o.child || len(o.anc) == maxDepth {
			switch {
			case !o.again:
				o.step, o.again = 0, true
				m.run(o, out)
			case o.climb == o.child:
				m.fail(o, EINVAL, out)
			default:
				// maxDepth directories name a path past PATH_MAX, which Linux answers ENAMETOOLONG.
				m.fail(o, ENAMETOOLONG, out)
			}
			return false
		}
		var p uint64
		if n := m.nodes[o.climb]; n != nil {
			p = n.parent
		}
		if p == 0 || o.again {
			m.get(o, 3, o.climb, meta.InodeParent, nil, out)
			o.waitP = true
			return false
		}
		o.anc, o.climb = append(o.anc, meta.Ancestor{Dir: o.climb, Parent: p}), p
	}
	return true
}
