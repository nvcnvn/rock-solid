package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// drainHeld answers every held read and applies every held Txn without answering it, as a
// daemon that stops before its answers come.
func (h *mount) drainHeld() {
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		if r := h.apply(h.sent[0].Txn); r.FailedCheck != -1 {
			h.t.Fatal(r)
		}
		h.sent = h.sent[1:]
	}
}

// restart starts the mount's daemon again, with nothing in hand.
func (h *mount) restart() {
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
}

// resend sends r again as the kernel does after a restart.
func (h *mount) resend(r fuseproto.Request) uint64 {
	r.Unique |= fuseproto.UniqueResend
	h.now++
	h.m.Request(&h.ctx, h.now, &r, &h.out)
	h.serve()
	return r.Unique
}

func TestAResentRequestWhoseLookupsNowFailGetsItsReplayRecordsResult(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.create(meta.RootInode, "f")
	h.create(meta.RootInode, "g")
	h.mkdir(meta.RootInode, "e")
	// Three requests in hand at once commit, and the daemon stops before their answers come.
	h.held = true
	unlinked := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	moved := h.rename(meta.RootInode, "g", d, "g")
	removed := h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("e")})
	h.drainHeld()
	h.held = false

	// The daemon restarts, and the kernel sends each request again; none finds its entry.
	h.restart()
	n := len(h.txns)
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: unlinked, NodeID: meta.RootInode, Name: []byte("f")}))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpRename, Unique: moved, NodeID: meta.RootInode, Name: []byte("g"), NewDir: d, NewName: []byte("g")}))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpRmdir, Unique: removed, NodeID: meta.RootInode, Name: []byte("e")}))
	if len(h.txns) != n+3 {
		t.Fatalf("%d Txns for three resent requests, want one each", len(h.txns)-n)
	}
	for _, tx := range h.txns[n:] {
		if tx.Replay == nil {
			t.Fatal("a resent request's Txn without its replay key")
		}
	}
	// A resent request whose first send never reached the shard fails as its lookup does.
	h.errno(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: 1000, NodeID: meta.RootInode, Name: []byte("f")}), ENOENT)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}), ENOENT)
}

// A LINK the kernel resent after a restart, whose directory another node removed since its first
// send applied, answers the entry its record says it made, with the inode's attributes as read
// now; one whose first send never applied fails as its lookup does.
func TestAResentLinkWhoseDirectoryIsGoneAnswersItsEntry(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	linked := h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: d, OldNodeID: ino, Name: []byte("l")})
	h.drainHeld()
	h.held = false

	h.restart()
	a := h.attr(ino)
	other := meta.FS{Volume: vol}
	if err := other.Unlink(d, []byte("l"), ino, &a, 0); err != nil {
		t.Fatal(err)
	}
	h.apply(&other.Txn)
	if err := other.Rmdir(meta.RootInode, []byte("d"), d, 0); err != nil {
		t.Fatal(err)
	}
	h.apply(&other.Txn)
	e := h.entry(h.resend(fuseproto.Request{Opcode: fuseproto.OpLink, Unique: linked, NodeID: d, OldNodeID: ino, Name: []byte("l")}))
	if e.NodeID != ino || e.Attr.Nlink != 1 {
		t.Fatalf("the resent link answered inode %x with %d links, want %x with 1", e.NodeID, e.Attr.Nlink, ino)
	}
	h.errno(h.resend(fuseproto.Request{Opcode: fuseproto.OpLink, Unique: 1000, NodeID: d, OldNodeID: ino, Name: []byte("l")}), ENOENT)
}

// A resent LINK whose directory is still there answers its record, with the link count the store holds.
func TestAResentLinkWhoseFirstSendAppliedAnswersTheStoresLinkCount(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	linked := h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: d, OldNodeID: ino, Name: []byte("l")})
	h.drainHeld()
	h.held = false
	h.restart()
	e := h.entry(h.resend(fuseproto.Request{Opcode: fuseproto.OpLink, Unique: linked, NodeID: d, OldNodeID: ino, Name: []byte("l")}))
	if st := h.attr(ino).Nlink; uint64(e.Attr.Nlink) != st {
		t.Errorf("resent link answered nlink %d, store holds %d", e.Attr.Nlink, st)
	}
}

// A resent UNLINK whose first send removed its file answers its record, though another node has
// made a directory of that name since.
func TestAResentUnlinkWhoseNameIsNowADirectoryAnswersItsRecord(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.held = true
	unlinked := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	h.drainHeld()
	h.held = false
	h.restart()
	other := meta.FS{Volume: vol}
	if err := other.Mkdir(meta.RootInode, meta.RootInode, []byte("f"), meta.RootInode+100, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2}, false, 0); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&other.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: unlinked, NodeID: meta.RootInode, Name: []byte("f")}))
}

// A resent REMOVEXATTR, and a resent SETXATTR with XATTR_CREATE, whose first sends applied answer
// their records, not ENODATA and EEXIST; ones whose first sends never applied answer those.
func TestAResentXattrChangeWhoseFirstSendAppliedAnswersItsRecord(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.ok(h.setxattr(ino, "user.r", []byte("1"), 0))
	h.held = true
	rm := h.send(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, NodeID: ino, Name: []byte("user.r")})
	h.drainHeld()
	cr := h.setxattr(ino, "user.c", []byte("1"), xattrCreate)
	h.drainHeld()
	h.held = false
	h.restart()
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, Unique: rm, NodeID: ino, Name: []byte("user.r")}))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpSetxattr, Unique: cr, NodeID: ino, Name: []byte("user.c"), Data: []byte("1"), Size: 1, OpFlags: xattrCreate}))
	h.errno(h.resend(fuseproto.Request{Opcode: fuseproto.OpRemovexattr, Unique: 1000, NodeID: ino, Name: []byte("user.r")}), ENODATA)
	h.errno(h.resend(fuseproto.Request{Opcode: fuseproto.OpSetxattr, Unique: 1002, NodeID: ino, Name: []byte("user.c"), Data: []byte("1"), Size: 1, OpFlags: xattrCreate}), EEXIST)
}

// A resent SYMLINK whose first send applied answers the inode it made.
func TestAResentSymlinkAnswersTheInodeItMade(t *testing.T) {
	h := newMount(t, Config{})
	h.held = true
	u := h.symlink(meta.RootInode, "s", "target")
	h.drainHeld()
	h.held = false
	h.restart()
	e := h.entry(h.resend(fuseproto.Request{Opcode: fuseproto.OpSymlink, Unique: u, NodeID: meta.RootInode, Name: []byte("s"), NewName: []byte("target")}))
	if l := h.entry(h.lookup(meta.RootInode, "s")); e.NodeID != l.NodeID {
		t.Errorf("resent symlink answered inode %x, the entry names %x", e.NodeID, l.NodeID)
	}
}
