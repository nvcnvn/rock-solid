package fsclient

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What a listing, a LOOKUP and a "." read at a daemon that holds the directory's parent and at one that
// restarted, which reads it beside the listing's first page alone.
func TestFileHandleReadsPerRequest(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	s := h.mkdir(d, "s")
	ino, _ := h.create(s, "f")
	count := func(r fuseproto.Request) (c [2]int) {
		h.held = true
		u := h.send(r)
		for rs := h.take(); len(rs) > 0; rs = h.take() {
			c[0]++
			c[1] += len(rs)
			for _, rd := range rs {
				h.answerRead(rd)
			}
			h.serve()
		}
		h.held = false
		h.ok(u)
		return c
	}
	list := func(dir, offset uint64) [2]int {
		o, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: dir})))
		return count(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: dir, Fh: o.Fh, Offset: offset, Size: 4096})
	}
	look := func(at uint64, name string) [2]int {
		return count(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: at, Name: []byte(name)})
	}
	check := func(what string, got, want [2]int) {
		if got != want {
			t.Errorf("%s: %d Reads in %d rounds, want %d in %d", what, got[1], got[0], want[1], want[0])
		}
	}
	check("a listing, the parent held", list(s, 0), [2]int{1, 1})
	h.restart()
	check("a listing's later page after a restart", list(s, 2), [2]int{1, 1})
	check("the first listing after a restart", list(s, 0), [2]int{1, 2})
	check("the second", list(s, 0), [2]int{1, 1})
	h.restart()
	check("a LOOKUP of a directory's name", look(d, "s"), [2]int{2, 3})
	check("a listing after it", list(s, 0), [2]int{1, 1})
	h.restart()
	check(`"." of a directory`, look(s, "."), [2]int{1, 1})
	check(`"." of a file`, look(ino, "."), [2]int{1, 1})
	check(`".." of a directory`, look(s, ".."), [2]int{2, 2})
	check("a listing of the root", list(meta.RootInode, 0), [2]int{1, 1})
}

// dotdot is the inode a listing of dir through fh names "..".
func (h *mount) dotdot(dir, fh uint64) uint64 {
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: dir, Fh: fh, Size: 4096}))
	return binary.LittleEndian.Uint64(b[fuseproto.DirentPlusSize(1)+128:])
}

// ".." of a directory moved while its listing is out names the old or the new parent and, listed
// again, the new one; LOOKUP ".." follows a move by another node; a removed directory names itself.
func TestFileHandleDotDotOfAMovedAndARemovedDirectory(t *testing.T) {
	h := newMount(t, Config{})
	a, b := h.mkdir(meta.RootInode, "a"), h.mkdir(meta.RootInode, "b")
	s := h.mkdir(a, "s")
	h.restart()
	h.entry(h.lookup(s, "."))
	o, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: s})))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: s, Fh: o.Fh, Size: 4096})
	rs := h.take()
	h.held = false
	h.ok(h.rename(a, "s", b, "s"))
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(u)
	if got := h.dotdot(s, o.Fh); got != b {
		t.Errorf("moved here while listed: .. is %#x, want %#x", got, b)
	}
	if e := h.entry(h.lookup(s, "..")); e.NodeID != b {
		t.Errorf("moved here: LOOKUP .. is %#x, want %#x", e.NodeID, b)
	}
	n := h.beside(1)
	n.entry(n.lookup(b, "s"))
	n.ok(n.rename(b, "s", a, "s"))
	if e := h.entry(h.lookup(s, "..")); e.NodeID != a {
		t.Errorf("moved elsewhere: LOOKUP .. is %#x, want %#x", e.NodeID, a)
	}
	n.ok(n.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: a, Name: []byte("s")}))
	h.errno(h.lookup(s, ".."), ENOENT)
	h.errno(h.lookup(s, "."), ENOENT)
	h.restart()
	o, _ = fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: s})))
	if got := h.dotdot(s, o.Fh); got != s {
		t.Errorf("removed: a listing's .. is %#x, want itself", got)
	}
}

// A listing resumed after "." alone, at a daemon that holds no parent, names it too.
func TestFileHandleAListingResumedAtDotDotNamesTheParent(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	s := h.mkdir(d, "s")
	h.restart()
	o, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: s})))
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: s, Fh: o.Fh, Offset: 1, Size: 4096}))
	if got := binary.LittleEndian.Uint64(b[128:]); got != d {
		t.Errorf("at offset 1, .. is %#x, want %#x", got, d)
	}
}
