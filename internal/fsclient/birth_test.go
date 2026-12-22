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

// births is the birth time key of each inode that has one.
func (h *mount) births() map[uint64]int64 {
	h.t.Helper()
	bs := map[uint64]int64{}
	for _, kv := range h.scanNow(Read{Start: []byte{meta.SpaceFS}, End: []byte{meta.SpaceFS + 1}, Limit: 10000}) {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) == nil && k.Tag == meta.InodeBirth && k.Inode&(1<<meta.SeqBits-1) != 0 {
			at, err := meta.DecodeBirth(kv.Value)
			if err != nil {
				h.t.Fatal(err)
			}
			bs[k.Inode] = at
		}
	}
	return bs
}

// Every way to make an inode keeps its birth time, no change moves it, and each way an inode goes
// takes the key with it.
func TestEveryKindOfInodeKeepsOneBirthTimeAndLeavesNone(t *testing.T) {
	h := newMount(t, Config{})
	root := len(h.births())
	mknod := func(name string, mode uint64) uint64 {
		return h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(mode), Rdev: 0x103})).NodeID
	}
	file, fh := h.create(meta.RootInode, "file")
	inodes := map[string]uint64{
		"file": file, "dir": h.mkdir(meta.RootInode, "dir"), "over": h.mkdir(meta.RootInode, "over"),
		"link": h.entry(h.symlink(meta.RootInode, "link", "file")).NodeID,
		"node": mknod("node", meta.ModeFile|0o644), "fifo": mknod("fifo", 0o010644), "char": mknod("char", 0o020644),
	}
	was := h.births()
	if len(was) != root+len(inodes) {
		t.Fatalf("%d birth times for %d inodes and %d before", len(was), len(inodes), root)
	}
	for name, i := range inodes {
		if a := h.attr(i); was[i] != a.Atime {
			t.Errorf("%s: born %d, made at %d", name, was[i], a.Atime)
		}
	}
	h.now += 1e9
	h.ok(h.write(file, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, file, fh))
	h.linkAgain(file, "second")
	for _, i := range inodes {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: i, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrUID, Mode: 0o600, UID: 9}}))
	}
	h.ok(h.rename(meta.RootInode, "file", inodes["dir"], "moved"))
	h.ok(h.rename(meta.RootInode, "link", meta.RootInode, "link2"))
	for i, at := range h.births() {
		if at != was[i] {
			t.Errorf("inode %#x: born %d, now %d", i, was[i], at)
		}
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("second")}))
	h.ok(h.rename(meta.RootInode, "dir", meta.RootInode, "over"))
	if _, ok := h.births()[inodes["over"]]; ok {
		t.Error("a directory renamed over left its birth time")
	}
	h.ok(h.rename(meta.RootInode, "link2", meta.RootInode, "node"))
	for _, name := range []string{"fifo", "char", "node"} {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)}))
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: inodes["dir"], Name: []byte("moved")}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("over")}))
	for i := range h.births() {
		var k meta.Key
		orphan := false
		for _, kv := range h.scanNow(Read{Start: []byte{meta.SpaceFS}, End: []byte{meta.SpaceFS + 1}, Limit: 10000}) {
			orphan = orphan || meta.DecodeKey(kv.Key, &k) == nil && k.Tag == meta.SlotOrphan && k.ID == i && k.Inode&(1<<meta.SeqBits-1) == 0
		}
		if i == meta.RootInode || orphan {
			continue
		}
		t.Errorf("inode %#x is gone, not an orphan, and keeps its birth time", i)
	}
}
