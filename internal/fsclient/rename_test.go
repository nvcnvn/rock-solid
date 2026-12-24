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
		h.t.Fatalf("no parent of %#x: %v", ino, err)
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
		t.Fatalf("the moved entry names %#x", e.NodeID)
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

// A directory renamed under a tree deeper than maxDepth fails ENAMETOOLONG once a fresh climb
// reaches the bound, rather than climbing again without end.
func TestARenameUnderATreeDeeperThanTheBoundFails(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "x")
	d := meta.RootInode
	for range maxDepth + 2 {
		d = h.mkdir(d, "a")
	}
	h.held = true
	u := h.rename(meta.RootInode, "x", d, "x")
	rounds := 0
	for ; rounds < 4*maxDepth && len(h.reads)+len(h.sent) > 0; rounds++ {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
		h.serve()
	}
	h.held = false
	if len(h.reads)+len(h.sent) > 0 {
		t.Fatalf("rename under a %d-deep tree still running after %d rounds", maxDepth+2, rounds)
	}
	h.errno(u, ENAMETOOLONG)
}

// A directory moved into one whose cached parents pass through it, though the store's no longer
// do, reads them again and moves.
func TestARenameIntoADirectoryWhoseCachedParentsPassThroughTheMovedOneReadsThemAgain(t *testing.T) {
	h := newMount(t, Config{})
	x := h.mkdir(meta.RootInode, "x")
	y := h.mkdir(x, "y")
	f := meta.FS{Volume: vol}
	r := meta.Rename{SrcDir: x, DstDir: meta.RootInode, Src: []byte("y"), Dst: []byte("y"), Child: y, ChildMode: meta.ModeDir}
	if err := f.Rename(&r, 5); err != nil {
		t.Fatal(err)
	}
	if res := h.apply(&f.Txn); res.FailedCheck != -1 {
		t.Fatal(res)
	}
	h.ok(h.rename(meta.RootInode, "x", y, "x"))
	if p := h.parent(x); p != y {
		t.Errorf("x's parent %x, want %x", p, y)
	}
}

// A rename into a directory whose ancestors, half of them cached from before other nodes moved them, form a
// circle asks the store no more often than there are directories, a few times over:
//   - this node makes a and a/b; another moves b to the root, makes b/c, and moves a into c;
//   - a mkdir here in a reads a's new parent, c, which this node never saw, and it still holds a for b's;
//   - it moves x into b: b's cached parent is a, a's is c, and the store says c's is b.
func TestARenameWhoseCachedAncestorsFormACircleIsAnsweredWithinAFewReads(t *testing.T) {
	h := newMount(t, Config{})
	x, a := h.mkdir(meta.RootInode, "x"), h.mkdir(meta.RootInode, "a")
	b := h.mkdir(a, "b")
	o := h.beside(1)
	o.ok(o.rename(a, "b", meta.RootInode, "b"))
	c := o.mkdir(b, "c")
	o.ok(o.rename(meta.RootInode, "a", c, "a"))
	h.mkdir(a, "d")

	h.held = true
	u := h.rename(meta.RootInode, "x", b, "x")
	reads := 0
	for ; len(h.reads)+len(h.sent) > 0; h.serve() {
		if len(h.reads) == 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
			continue
		}
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		reads++
	}
	h.ok(u)
	if p := h.parent(x); p != b {
		t.Errorf("x's parent %#x, want %#x", p, b)
	}
	if reads > 20 {
		t.Errorf("the rename read the store %d times, among 5 directories", reads)
	}
}

// An open directory that a rename replaced answers fstat with its attributes and no links, as
// Linux and NFS do (generic/035, #205); so does one an rmdir removed.
func TestAnOpenDirectoryRemovedByARenameOrAnRmdirAnswersItsAttributesWithNoLinks(t *testing.T) {
	h := newMount(t, Config{})
	h.mkdir(meta.RootInode, "a")
	b, c := h.mkdir(meta.RootInode, "b"), h.mkdir(meta.RootInode, "c")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: b}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: c}))
	h.ok(h.rename(meta.RootInode, "a", meta.RootInode, "b"))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("c")}))
	for _, ino := range []uint64{b, c} {
		_, _, a, err := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})))
		if err != nil || a.Ino != ino || a.Mode != uint32(meta.ModeDir|0o755) || a.Nlink != 0 {
			t.Fatalf("fstat of removed directory %#x: %+v, %v", ino, a, err)
		}
	}
}
