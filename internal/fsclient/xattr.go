package fsclient

import (
	"bytes"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// xattrsCached is how many xattr heads an attribute fetch reads with the attributes, which the
// node keeps for as long as the kernel may keep the attributes; listLimit is the most a LISTXATTR
// the cache does not answer scans.
const (
	xattrsCached = 8
	listLimit    = 1024
)

// capability is the xattr the kernel removes before an unprivileged write when GETXATTR answers it
// is there, failing the write on any error but EOPNOTSUPP, so its presence is never answered from
// the cache: another node's write may have removed it.
var capability = []byte("security.capability")

// posixACL begins the names of a file's POSIX ACLs, which are refused: no FUSE_POSIX_ACL is
// negotiated, so the kernel would never apply one. An older build stored them, and they are not listed.
var posixACL = []byte("system.posix_acl_")

// attrSlot is the token slot of an attribute fetch, which tookScan takes.
const attrSlot = -2

// setxattr(2)'s flags.
const (
	xattrCreate  = 1
	xattrReplace = 2
)

// tookScan takes an attribute fetch's answer: the attributes into slot 0, and each xattr head
// after them into o.scan, its key cut to the xattr's name.
func (m *Machine) tookScan(o *op, kvs []meta.KV) {
	o.got[0], o.scan = got{}, o.scan[:0]
	for _, kv := range kvs {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) != nil {
			continue
		}
		start := len(o.vbuf)
		o.vbuf = append(append(o.vbuf, kv.Key...), kv.Value...)
		end := start + len(kv.Key)
		switch {
		case k.Tag == meta.InodeAttr:
			o.got[0] = got{o.vbuf[end:len(o.vbuf):len(o.vbuf)], true}
		case k.Tag == meta.SlotPurge:
			o.got[3] = got{o.vbuf[end:len(o.vbuf):len(o.vbuf)], true}
		case k.Tag == meta.InodeXattr && o.got[0].ok:
			o.scan = append(o.scan, meta.KV{Key: o.vbuf[end-len(k.Name) : end : end], Value: o.vbuf[end:len(o.vbuf):len(o.vbuf)]})
		}
	}
}

// cachedXattr looks name up in the xattrs ino's node read with its attributes: its head, whether
// it is there, and whether the cache knows, being current and holding it, every xattr, or the heads
// past name, as the fetch scans them in key order.
func (m *Machine) cachedXattr(ino uint64, name []byte) (head []byte, ok, known bool) {
	n := m.nodes[ino]
	if n == nil || m.tick >= n.xUntil {
		return nil, false, false
	}
	for _, kv := range n.xattrs {
		if bytes.Equal(kv.Key, name) {
			return kv.Value, true, true
		}
	}
	return nil, false, n.xall || len(n.xattrs) > 0 && bytes.Compare(name, n.xattrs[len(n.xattrs)-1].Key) < 0
}

// listed appends name to a LISTXATTR's reply, unless it is a POSIX ACL.
func listed(reply, name []byte) []byte {
	if bytes.HasPrefix(name, posixACL) {
		return reply
	}
	return append(append(reply, name...), 0)
}

// sized answers a GETXATTR or LISTXATTR with v, or with its length when the request asks for that.
func (m *Machine) sized(o *op, v []byte, out *Output) {
	switch {
	case o.req.Size == 0:
		out.Replies = fuseproto.AppendXattrSize(out.Replies, o.req.Unique, uint32(len(v)))
	case len(v) > int(o.req.Size):
		m.fail(o, ERANGE, out)
		return
	default:
		out.Replies = fuseproto.AppendData(out.Replies, o.req.Unique, v)
	}
	m.end(o, out)
}

// getxattr serves GETXATTR from the node's cached heads while they are current, but for a
// capability they hold, or else from an attribute fetch that refills them, as the kernel asks for
// security.capability before every write; or a read of the head when neither answers; and then
// the pieces past the head.
func (m *Machine) getxattr(o *op, out *Output) {
	ino := o.req.NodeID
	switch o.step {
	case 0, 3:
		if m.grantAsks(o, out) {
			return
		}
		if bytes.HasPrefix(o.req.Name, posixACL) {
			m.fail(o, EOPNOTSUPP, out)
			return
		}
		if o.step == 3 {
			if m.older(o, ino) {
				m.fetch(o, ino, false, out)
				return
			}
			m.took(o, ino)
		}
		head, ok, known := m.cachedXattr(ino, o.req.Name)
		switch {
		case o.again || !known && (o.step == 3 || m.cacheFor() == 0) || ok && o.step == 0 && bytes.Equal(o.req.Name, capability):
			o.step = 1
			m.get(o, 0, ino, meta.InodeXattr, o.req.Name, out)
			return
		case !known:
			o.step = 3
			m.fetch(o, ino, false, out)
			return
		}
		o.step = 1
		start := len(o.vbuf)
		o.vbuf = append(o.vbuf, head...)
		o.got[0] = got{o.vbuf[start:len(o.vbuf):len(o.vbuf)], ok}
		fallthrough
	case 1:
		if !o.got[0].ok {
			m.fail(o, ENODATA, out)
			return
		}
		if m.pieces(o, ino, meta.InodeXattr, o.req.Name, o.got[0].v, out) {
			o.step = 2
			return
		}
		fallthrough
	case 2:
		if v, ok := m.joined(o, o.got[0].v, out); ok {
			m.sized(o, v, out)
		}
	}
}

// listxattr serves LISTXATTR from the node's cached heads when they are current and all of them,
// or a scan of the inode's heads.
func (m *Machine) listxattr(o *op, out *Output) {
	ino := o.req.NodeID
	if o.step == 0 {
		if n := m.nodes[ino]; n != nil && m.tick < n.xUntil && n.xall {
			o.reply = o.reply[:0]
			for _, kv := range n.xattrs {
				o.reply = listed(o.reply, kv.Key)
			}
			m.sized(o, o.reply, out)
			return
		}
		o.vbuf = m.bound(o.vbuf, ino, meta.InodeXattr)
		start := len(o.vbuf)
		o.vbuf = m.bound(o.vbuf, ino, meta.InodeXattr+1)
		out.Reads = append(out.Reads, Read{Token: m.token(o, -1, waitRead), Start: o.vbuf[:start:start], End: o.vbuf[start:], Limit: listLimit})
		o.step = 1
		return
	}
	if len(o.scan) == listLimit {
		// ponytail: a list is cut at listLimit heads; scan in rounds if an inode ever needs more.
		m.fail(o, E2BIG, out)
		return
	}
	o.reply = o.reply[:0]
	for _, kv := range o.scan {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) == nil {
			o.reply = listed(o.reply, k.Name)
		}
	}
	m.sized(o, o.reply, out)
}

// setxattr serves SETXATTR and REMOVEXATTR: the inode's attributes, a directory's parent and the
// head there read, then the Txn, which checks the inode is still there and the head as read, and
// moves the inode's ctime; the node's cached heads go, and a fetch read before is fetched again.
func (m *Machine) setxattr(o *op, out *Output) {
	ino, remove := o.req.NodeID, o.req.Opcode == fuseproto.OpRemovexattr
	switch o.step {
	case 0:
		switch {
		case bytes.HasPrefix(o.req.Name, posixACL):
			m.fail(o, EOPNOTSUPP, out)
			return
		case len(o.req.Name) > NameMax:
			m.fail(o, ERANGE, out)
			return
		case len(o.xval) > meta.MaxSplit:
			m.fail(o, E2BIG, out)
			return
		}
		m.get(o, 0, ino, meta.InodeAttr, nil, out)
		if ino != meta.RootInode {
			m.get(o, 1, ino, meta.InodeParent, nil, out)
		}
		m.get(o, 2, ino, meta.InodeXattr, o.req.Name, out)
		o.step = 1
	case 1:
		var up uint64
		if !tookAttr(o, 0, &o.attr) {
			m.fail(o, ENOENT, out)
			return
		}
		if o.attr.Mode&meta.ModeType == meta.ModeDir && ino != meta.RootInode {
			p, err := meta.DecodeParent(o.got[1].v)
			if !o.got[1].ok || err != nil {
				m.fail(o, ENOENT, out)
				return
			}
			up = p
		}
		var head []byte
		if o.got[2].ok {
			head = o.got[2].v
		}
		create := o.req.OpFlags&xattrCreate != 0
		switch {
		case (remove || o.req.OpFlags&xattrReplace != 0) && head == nil:
			m.fail(o, ENODATA, out)
			return
		case create && head != nil:
			m.fail(o, EEXIST, out)
			return
		}
		o.step = 3
		if remove {
			m.build(o, o.fs.RemoveXattr(ino, &o.attr, up, o.req.Name, head, o.now), out)
		} else {
			m.build(o, o.fs.SetXattr(ino, &o.attr, up, o.req.Name, o.xval, head, create, o.now), out)
		}
	case -1:
		if n := m.nodes[ino]; n != nil {
			n.xUntil = 0
			a := o.attr
			a.Ctime = max(a.Ctime+1, o.now)
			switch {
			case m.plant.ctimeAlone:
				n.attr.Ctime = a.Ctime
				m.change(n)
			case o.replayed || a.Mode&meta.ModeType == meta.ModeDir:
				// Its Txn did not check that a is what it changed.
				m.change(n)
			case !m.passed(n, &a):
				m.take(n, &o.attr, &a, o.now)
			}
		}
		m.empty(o, out)
	}
}
