package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func (h *mount) rename(dir uint64, name string, to uint64, newName string) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: dir, Name: []byte(name), NewDir: to, NewName: []byte(newName)})
}

// parent is directory ino's P as the store holds it.
func (h *mount) parent(ino uint64) uint64 {
	h.t.Helper()
	k := h.m.key(nil, ino, meta.InodeParent, nil)
	var r meta.ScanResult
	if err := h.s.Scan(k, append(k, 0), 1, &r); err != nil || len(r.KVs) != 1 {
		h.t.Fatalf("no parent of %x: %v", ino, err)
	}
	p, err := meta.DecodeParent(r.KVs[0].Value)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func TestARenameAcrossDirectoriesMovesTheEntryAndTheInodesCtime(t *testing.T) {
	h := newMount(t, Config{})
	a, b := h.mkdir(meta.RootInode, "a"), h.mkdir(meta.RootInode, "b")
	f, _ := h.create(a, "f")
	h.ok(h.rename(a, "f", b, "g"))
	if a := h.attr(f); a.Ctime != h.now {
		t.Fatalf("the renamed file's ctime %d, want %d", a.Ctime, h.now)
	}
	h.errno(h.lookup(a, "f"), ENOENT)
	if e := h.entry(h.lookup(b, "g")); e.NodeID != f {
		t.Fatalf("the moved entry names %x", e.NodeID)
	}

	c := h.mkdir(a, "c")
	h.create(c, "x")
	h.ok(h.rename(a, "c", b, "c"))
	if p := h.parent(c); p != b {
		t.Fatalf("the moved directory's parent %x, want %x", p, b)
	}
	if na, nb := h.attr(a).Nlink, h.attr(b).Nlink; na != 2 || nb != 3 {
		t.Fatalf("parents' links %d and %d after a directory moved from one to the other", na, nb)
	}
	if a := h.attr(c); a.Ctime != h.now {
		t.Fatalf("the moved directory's ctime %d, want %d", a.Ctime, h.now)
	}
	if e := h.entry(h.lookup(c, "x")); e.NodeID == 0 {
		t.Fatal("the moved directory lost its entry")
	}
	// Over an empty directory in another parent, which goes.
	e := h.mkdir(a, "e")
	h.ok(h.rename(b, "c", a, "e"))
	if na, nb := h.attr(a).Nlink, h.attr(b).Nlink; na != 3 || nb != 2 {
		t.Fatalf("parents' links %d and %d after a directory replaced another", na, nb)
	}
	if h.keys(e, meta.InodeAttr) != 0 {
		t.Fatal("the replaced directory's attributes remain")
	}
}

func TestADirectoryRenamedUnderItselfIsRefused(t *testing.T) {
	h := newMount(t, Config{})
	x := h.mkdir(meta.RootInode, "x")
	y := h.mkdir(x, "y")
	z := h.mkdir(y, "z")
	n := len(h.txns)
	h.errno(h.rename(meta.RootInode, "x", z, "x"), EINVAL)
	h.errno(h.rename(meta.RootInode, "x", x, "x2"), EINVAL)
	if len(h.txns) != n {
		t.Fatalf("%d Txns sent for renames refused before one", len(h.txns)-n)
	}

	// Another node moves w under v; the mount, which cached w's parent as the root, moves v
	// under w: the Txn's check of that parent fails, and the ancestors read again refuse it.
	v, w := h.mkdir(meta.RootInode, "v"), h.mkdir(meta.RootInode, "w")
	f := meta.FS{Volume: vol}
	if err := f.Rename(&meta.Rename{SrcDir: meta.RootInode, DstDir: v, Src: []byte("w"), Dst: []byte("w"), Child: w, ChildMode: meta.ModeDir, Ancestors: []meta.Ancestor{{Dir: v, Parent: meta.RootInode}}}, h.now); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&f.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.errno(h.rename(meta.RootInode, "v", w, "v"), EINVAL)
	if p := h.parent(v); p != meta.RootInode {
		t.Fatalf("v moved under %x", p)
	}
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
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		if r := h.apply(h.sent[0].Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		h.sent = h.sent[1:]
	}
	h.held = false

	// The daemon restarts, and the kernel sends each request again; none finds its entry.
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	resend := func(r fuseproto.Request) uint64 {
		r.Unique |= fuseproto.UniqueResend
		h.now++
		h.m.Request(&h.ctx, h.now, &r, &h.out)
		h.serve()
		return r.Unique
	}
	n := len(h.txns)
	h.ok(resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: unlinked, NodeID: meta.RootInode, Name: []byte("f")}))
	h.ok(resend(fuseproto.Request{Opcode: fuseproto.OpRename, Unique: moved, NodeID: meta.RootInode, Name: []byte("g"), NewDir: d, NewName: []byte("g")}))
	h.ok(resend(fuseproto.Request{Opcode: fuseproto.OpRmdir, Unique: removed, NodeID: meta.RootInode, Name: []byte("e")}))
	if len(h.txns) != n+3 {
		t.Fatalf("%d Txns for three resent requests, want one each", len(h.txns)-n)
	}
	for _, tx := range h.txns[n:] {
		if tx.Replay == nil {
			t.Fatal("a resent request's Txn without its replay key")
		}
	}
	// A resent request whose first send never reached the shard fails as its lookup does.
	h.errno(resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: 1000, NodeID: meta.RootInode, Name: []byte("f")}), ENOENT)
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
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		if r := h.apply(h.sent[0].Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		h.sent = h.sent[1:]
	}
	h.held = false

	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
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
	resend := func(r fuseproto.Request) uint64 {
		r.Unique |= fuseproto.UniqueResend
		h.now++
		h.m.Request(&h.ctx, h.now, &r, &h.out)
		h.serve()
		return r.Unique
	}
	e := h.entry(resend(fuseproto.Request{Opcode: fuseproto.OpLink, Unique: linked, NodeID: d, OldNodeID: ino, Name: []byte("l")}))
	if e.NodeID != ino || e.Attr.Nlink != 1 {
		t.Fatalf("the resent link answered inode %x with %d links, want %x with 1", e.NodeID, e.Attr.Nlink, ino)
	}
	h.errno(resend(fuseproto.Request{Opcode: fuseproto.OpLink, Unique: 1000, NodeID: d, OldNodeID: ino, Name: []byte("l")}), ENOENT)
}
