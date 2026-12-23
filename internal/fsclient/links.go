package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// SymlinkMax is the longest symlink target, PATH_MAX less its terminating zero.
const SymlinkMax = 4095

// The special file types MKNOD makes beside regular files.
const (
	modeFIFO   uint64 = 0o010000
	modeChar   uint64 = 0o020000
	modeBlock  uint64 = 0o060000
	modeSocket uint64 = 0o140000
)

// device reports a character or block device node, whose attributes' size field holds its device number.
func device(mode uint64) bool {
	t := mode & meta.ModeType
	return t == modeChar || t == modeBlock
}

// special reports a type MKNOD makes: a regular file, a FIFO, a socket or a device node.
func special(mode uint64) bool {
	switch mode & meta.ModeType {
	case meta.ModeFile, modeFIFO, modeSocket, modeChar, modeBlock:
		return true
	}
	return false
}

// link serves LINK: a new name in the request's directory for the inode OldNodeID, whose
// attributes the Txn checks, so a racing last unlink makes it read again. One resent whose record
// answers shows the attributes read since, which hold its link.
func (m *Machine) link(o *op, out *Output) {
	dir, ino := o.req.NodeID, o.req.OldNodeID
	switch o.step {
	case 0:
		if len(o.req.Name) > NameMax {
			m.fail(o, ENAMETOOLONG, out)
			return
		}
		m.up(o, dir, out)
		m.get(o, 2, ino, meta.InodeAttr, nil, out)
		o.step = 1
	case 1:
		if !tookAttr(o, 2, &o.attr) || o.attr.Nlink == 0 {
			m.fail(o, ENOENT, out)
			return
		}
		if !m.gotUp(o, dir) {
			m.fail(o, ENOENT, out)
			return
		}
		if o.attr.Mode&meta.ModeType == meta.ModeDir {
			m.fail(o, EPERM, out)
			return
		}
		o.child, o.step = ino, 3
		m.build(o, o.fs.Link(dir, m.node(dir).parent, o.req.Name, ino, &o.attr, o.now), out)
	case -1:
		n, from := m.node(ino), o.attr
		if !o.replayed {
			o.attr.Nlink, o.attr.Ctime = o.attr.Nlink+1, meta.Ctime(&o.attr, o.now)
		}
		if !m.passed(n, &o.attr) {
			m.take(n, &from, &o.attr, o.now)
		}
		if !m.showable(o, ino, out) {
			return
		}
		fallthrough
	case stepShown:
		n := m.node(ino)
		n.lookups++
		a := shown(n)
		e := m.landedEntry(o, ino, &a)
		out.Replies = fuseproto.AppendEntry(out.Replies, o.req.Unique, &e)
		m.end(o, out)
	}
}

// readlink serves READLINK from the symlink's target, read in pieces past its head.
func (m *Machine) readlink(o *op, out *Output) {
	ino := o.req.NodeID
	switch o.step {
	case 0:
		m.get(o, 0, ino, meta.InodeTarget, nil, out)
		o.step = 1
	case 1:
		if !o.got[0].ok {
			m.fail(o, EINVAL, out)
			return
		}
		if m.pieces(o, ino, meta.InodeTarget, nil, o.got[0].v, out) {
			o.step = 2
			return
		}
		fallthrough
	case 2:
		v, ok := m.joined(o, o.got[0].v, out)
		if !ok {
			return
		}
		out.Replies = fuseproto.AppendData(out.Replies, o.req.Unique, v)
		m.end(o, out)
	}
}

// pieces reads the pieces after head, the head of inode's split value of tag and name, into o's
// scan; false when the head holds the whole value or does not decode.
func (m *Machine) pieces(o *op, inode uint64, tag byte, name, head []byte, out *Output) bool {
	n, _, err := meta.DecodeHead(head)
	if err != nil || n == 0 {
		return false
	}
	o.scan = o.scan[:0]
	for i := 1; i <= n; i++ {
		start := len(o.vbuf)
		o.vbuf, _ = meta.AppendKey(o.vbuf, &meta.Key{Space: meta.SpaceFS, Volume: m.cfg.Volume, Inode: inode, Tag: tag | meta.PieceBit, Piece: byte(i), Name: name})
		k := o.vbuf[start:len(o.vbuf):len(o.vbuf)]
		o.vbuf = append(append(o.vbuf, k...), 0)
		out.Reads = append(out.Reads, Read{Token: m.token(o, -1, waitRead), Start: k, End: o.vbuf[start+len(k) : len(o.vbuf) : len(o.vbuf)], Limit: 1})
	}
	return true
}

// maxRereads bounds the reads again of a split value whose pieces do not join its head, which a
// corrupt piece never does.
const maxRereads = 16

// joined is the value of head and the pieces read after it, in o.reply; false with o answered
// EIO when the head does not decode, or sent from step 0 again when a piece is gone or the pieces
// are not the head's value's, as a set since the head was read leaves them.
func (m *Machine) joined(o *op, head []byte, out *Output) ([]byte, bool) {
	n, v, err := meta.DecodeHead(head)
	if err != nil {
		m.fail(o, EIO, out)
		return nil, false
	}
	o.reply = append(o.reply[:0], v...)
	for i := 1; i <= n; i++ {
		var p []byte
		for _, kv := range o.scan {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) == nil && int(k.Piece) == i {
				p = kv.Value
			}
		}
		if p == nil {
			return m.reread(o, out)
		}
		if o.reply, err = meta.AppendPiece(o.reply, p, i, n); err != nil {
			return m.reread(o, out)
		}
	}
	if !meta.Whole(head, o.reply) {
		return m.reread(o, out)
	}
	return o.reply, true
}

// reread sends o from step 0 again, or answers it EIO once it did maxRereads times.
func (m *Machine) reread(o *op, out *Output) ([]byte, bool) {
	if o.rereads == maxRereads {
		m.fail(o, EIO, out)
		return nil, false
	}
	o.rereads++
	o.step, o.again = 0, true
	m.run(o, out)
	return nil, false
}
