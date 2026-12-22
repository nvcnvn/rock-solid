package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A STATX that asks for the birth time gets the time its inode was made, on every node and after
// its other times change, and none for an inode of a build that kept none; one that does not ask
// reads nothing more than a GETATTR.
func TestStatxAnswersTheBirthTime(t *testing.T) {
	h := newMount(t, Config{})
	h.now = 1_700_000_000e9
	ino, _ := h.create(meta.RootInode, "f")
	dir := h.mkdir(meta.RootInode, "d")
	link := h.entry(h.symlink(meta.RootInode, "l", "f")).NodeID
	statx := func(m *mount, ino uint64) (fuseproto.Attr, *fuseproto.Time) {
		t.Helper()
		_, _, a, birth, err := fuseproto.DecodeStatxOut(m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino, StatxMask: fuseproto.StatxBasic | fuseproto.StatxBtime})))
		if err != nil {
			t.Fatal(err)
		}
		return a, birth
	}
	h.now += 5e9
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrMtime, Mode: 0o600, Mtime: 3}}))
	for _, m := range []*mount{h, otherNode(h)} {
		for _, i := range []uint64{ino, dir, link} {
			if a, birth := statx(m, i); a.Ino != i || birth == nil || birth.Sec != 1_700_000_000 || *birth != (fuseproto.Time{Sec: a.Atime, Nsec: a.AtimeNsec}) {
				t.Errorf("inode %x: born %v with attributes %+v, want the atime, the create's", i, birth, a)
			}
		}
	}

	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino, StatxMask: fuseproto.StatxBasic})
	if n := len(h.take()); n != 1 {
		t.Errorf("a STATX of the basic fields sent %d reads, want 1", n)
	}
}

func TestStatxOfAnInodeWithNoBirthTimeReportsNone(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	k := h.m.key(nil, ino, meta.InodeBirth, nil)
	if r := h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(k)}}); r.FailedCheck >= 0 {
		t.Fatal(r)
	}
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino, StatxMask: fuseproto.StatxBasic | fuseproto.StatxBtime}))
	if _, _, a, birth, err := fuseproto.DecodeStatxOut(b); err != nil || a.Ino != ino || birth != nil {
		t.Fatalf("attributes %+v, born %v, %v; want the attributes and no birth time", a, birth, err)
	}
}

// STATXs of one inode that take each other's fetch each answer the birth time.
func TestStatxsRidingOneFetchAnswerTheBirthTime(t *testing.T) {
	h := newMount(t, Config{})
	h.now = 7e9
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	var us []uint64
	for range 3 {
		us = append(us, h.send(fuseproto.Request{Opcode: fuseproto.OpStatx, NodeID: ino, StatxMask: fuseproto.StatxBasic | fuseproto.StatxBtime}))
	}
	h.held = false
	h.settle()
	h.serve()
	for _, u := range us {
		if _, _, _, birth, err := fuseproto.DecodeStatxOut(h.ok(u)); err != nil || birth == nil || birth.Sec != 7 {
			t.Errorf("request %d: born %v, %v", u, birth, err)
		}
	}
}
