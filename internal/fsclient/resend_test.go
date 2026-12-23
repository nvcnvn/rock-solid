package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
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

// restartLost restarts the mount's daemon after its session lapsed, so it serves under a new one,
// with the requests the kernel resends read.
func (h *mount) restartLost(resent ...uint64) {
	old := h.m
	h.restart()
	h.m.firstSent = old.firstSent
	h.m.cfg.Session++
	g := &Mount{m: h.m, session: h.m.cfg.Session}
	for _, u := range resent {
		g.waiting = append(g.waiting, waitingFrame{frame: binary.LittleEndian.AppendUint64(make([]byte, 8), u|fuseproto.UniqueResend)})
	}
	g.leaves(old.cfg.Session)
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
		t.Fatalf("the resent link answered inode %#x with %d links, want %#x with 1", e.NodeID, e.Attr.Nlink, ino)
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
	h.create(meta.RootInode, "pre")
	h.held = true
	u := h.symlink(meta.RootInode, "s", "target")
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns for one symlink", len(h.sent))
	}
	h.drainHeld()
	h.held = false
	h.restart()
	e := h.entry(h.resend(fuseproto.Request{Opcode: fuseproto.OpSymlink, Unique: u, NodeID: meta.RootInode, Name: []byte("s"), NewName: []byte("target")}))
	if l := h.entry(h.lookup(meta.RootInode, "s")); e.NodeID != l.NodeID {
		t.Errorf("resent symlink answered inode %#x, the entry names %#x", e.NodeID, l.NodeID)
	}
}

// pump answers held reads, then held Txns, one at a time, at most n of them; false while any is left.
func (h *mount) pump(n int) bool {
	for ; n > 0 && len(h.reads)+len(h.sent) > 0; n-- {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		} else {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		}
		h.serve()
	}
	return len(h.reads)+len(h.sent) == 0
}

// failedRenameOverADirectory renames the directory a over the non-empty directory b, a first
// send whose record holds its ENOTEMPTY at a check past index 1, and restarts the daemon before
// the answer comes. It returns the rename's unique and a's and b's inodes, and b's file x.
func failedRenameOverADirectory(t *testing.T) (h *mount, u, a, b, x uint64) {
	h = newMount(t, Config{})
	a = h.mkdir(meta.RootInode, "a")
	b = h.mkdir(meta.RootInode, "b")
	x, _ = h.create(b, "x")
	h.held = true
	u = h.rename(meta.RootInode, "a", meta.RootInode, "b")
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns for one rename", len(h.sent))
	}
	if r := h.apply(h.sent[0].Txn); r.FailedCheck < 2 {
		t.Fatalf("the rename's first send failed at check %d", r.FailedCheck)
	}
	h.sent, h.held = nil, false
	h.restart()
	return h, u, a, b, x
}

func renameRequest(u uint64) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpRename, Unique: u, NodeID: meta.RootInode, Name: []byte("a"), NewDir: meta.RootInode, NewName: []byte("b")}
}

// moveAway renames b to c as another node.
func (h *mount) moveAway(b uint64) {
	other := meta.FS{Volume: vol}
	if err := other.Rename(&meta.Rename{SrcDir: meta.RootInode, DstDir: meta.RootInode, Src: []byte("b"), Dst: []byte("c"), Child: b, ChildMode: meta.ModeDir}, 0); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&other.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// A resent RENAME whose first send failed over a directory another node moved away since runs
// again and renames: its rebuilt Txn holds a Put where the record's failed check was, which read
// against it would send the same Txn again without end.
func TestAResentRenameWhoseFailedTargetMovedAwayRunsAgain(t *testing.T) {
	h, u, a, b, _ := failedRenameOverADirectory(t)
	h.moveAway(b)
	h.held = true
	h.resend(renameRequest(u))
	if !h.pump(200) {
		t.Fatal("the resent rename is still running after 200 answers")
	}
	h.held = false
	h.ok(u | fuseproto.UniqueResend)
	if e := h.entry(h.lookup(meta.RootInode, "b")); e.NodeID != a {
		t.Fatalf("b names %#x, not a's %#x", e.NodeID, a)
	}
}

// A resent RENAME whose two lookups both name a, as another node emptied and removed b and moved
// a to b between them, builds a Txn shorter than the index of its record's failed check; it runs
// again and fails as its lookup of a does.
func TestAResentRenameWhoseTxnShrankBelowItsRecordsFailureRunsAgain(t *testing.T) {
	h, u, a, b, x := failedRenameOverADirectory(t)
	h.held = true
	h.resend(renameRequest(u))
	if len(h.reads) != 2 {
		t.Fatalf("%d reads", len(h.reads))
	}
	reads := h.reads
	h.reads = nil
	h.answerRead(reads[0])
	xa := h.attr(x)
	other := meta.FS{Volume: vol}
	for _, build := range []func() error{
		func() error { return other.Unlink(b, []byte("x"), x, &xa, 0) },
		func() error { return other.Rmdir(meta.RootInode, []byte("b"), b, 0) },
		func() error {
			return other.Rename(&meta.Rename{SrcDir: meta.RootInode, DstDir: meta.RootInode, Src: []byte("a"), Dst: []byte("b"), Child: a, ChildMode: meta.ModeDir}, 0)
		},
	} {
		if err := build(); err != nil {
			t.Fatal(err)
		}
		if r := h.apply(&other.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
	}
	h.answerRead(reads[1])
	h.held = false
	h.serve()
	h.errno(u|fuseproto.UniqueResend, ENOENT)
}

// A resent RENAME run again that renames, whose answer a second restart loses, answers the
// record of that run when the kernel sends it once more, though its source is gone.
func TestAResentRenameRunAgainAnswersThatRunsRecordAfterASecondRestart(t *testing.T) {
	h, u, a, b, _ := failedRenameOverADirectory(t)
	h.moveAway(b)
	h.held = true
	h.resend(renameRequest(u))
	for txns := 0; len(h.reads)+len(h.sent) > 0; {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
			h.serve()
			continue
		}
		s := h.sent[0]
		h.sent = h.sent[1:]
		if txns++; txns == 2 {
			if r := h.apply(s.Txn); r.FailedCheck != -1 {
				t.Fatalf("the rename's run again failed at check %d", r.FailedCheck)
			}
			break
		}
		h.answerTxn(s)
		h.serve()
	}
	h.reads, h.sent, h.held = nil, nil, false
	h.restart()
	h.ok(h.resend(renameRequest(u)))
	if e := h.entry(h.lookup(meta.RootInode, "b")); e.NodeID != a {
		t.Fatalf("b names %#x, not a's %#x", e.NodeID, a)
	}
}

// A resent RENAME that failed under both its replay IDs, sent once more after the directory it failed
// over moved away, fails and renames nothing: its Txn is no longer the one the records are of.
func TestAResentRenameThatFailedUnderBothReplayIDsFails(t *testing.T) {
	h, u, a, b, _ := failedRenameOverADirectory(t)
	h.errno(h.resend(renameRequest(u)), ENOTEMPTY)
	h.restart()
	h.moveAway(b)
	h.replies, h.held = nil, true
	h.resend(renameRequest(u))
	if !h.pump(200) {
		t.Fatal("the resent rename is still running after 200 answers")
	}
	h.held = false
	h.errno(u|fuseproto.UniqueResend, EIO)
	if e := h.entry(h.lookup(meta.RootInode, "a")); e.NodeID != a {
		t.Fatalf("a names %#x, not %#x", e.NodeID, a)
	}
}

// Two requests the kernel resends after a restart in another order than their IDs, as it requeues
// them by hash bucket: the higher one's Txn, applied first, drops no record of the lower one,
// which its record answers. A request the kernel sends after them drops records again.
func TestResendsOutOfIDOrderKeepEachOthersRecords(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.create(meta.RootInode, "g")
	h.held = true
	low := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	h.drainHeld()
	high := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("g")})
	h.reads, h.sent, h.held = nil, nil, false
	h.restart()
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: high, NodeID: meta.RootInode, Name: []byte("g")}))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: low, NodeID: meta.RootInode, Name: []byte("f")}))
	h.create(meta.RootInode, "h")
	if tx := h.txns[len(h.txns)-1]; tx.Oldest <= high {
		t.Fatalf("a request sent after the resends carries oldest %d, not past theirs", tx.Oldest)
	}
}

// A mount that named an oldest request while the kernel still had a lower one to send again would have
// that one, which a process waits for, taken for a late copy: it fails, and the mount counts it.
func TestAWaitedCallTakenForALateCopyFailsAndIsCounted(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.create(meta.RootInode, "g")
	h.held = true
	low := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	high := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("g")})
	h.reads, h.sent, h.held = nil, nil, false
	h.restart()
	h.m.plant.oldestResending = true
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: high, NodeID: meta.RootInode, Name: []byte("g")}))
	errno, _ := h.reply(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: low, NodeID: meta.RootInode, Name: []byte("f")}))
	var f ops.Mount
	h.m.fact(h.ctx.Now, &f)
	if errno != int32(EIO) || f.ForgottenCalls != 1 {
		t.Fatalf("the unlink was answered errno %d, and the mount counts %d forgotten calls", errno, f.ForgottenCalls)
	}
}

// A resent UNLINK whose first send applied, whose name another node linked to the same inode
// again since, leaves the link count the mount caches for the inode, taken by a lookup of its
// other name after the restart, as the store holds it.
func TestAResentUnlinkWhoseFirstSendAppliedKeepsTheCachedLinkCount(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	h.drainHeld()
	h.held = false
	h.restart()
	h.linkAgain(ino, "f")
	h.entry(h.lookup(meta.RootInode, "g"))
	h.ok(h.resend(fuseproto.Request{Opcode: fuseproto.OpUnlink, Unique: u, NodeID: meta.RootInode, Name: []byte("f")}))
	if n, st := h.m.nodes[ino], h.attr(ino).Nlink; n == nil || n.attr.Nlink != st {
		t.Fatalf("the mount caches %+v, the store holds %d links", n, st)
	}
}

// A resent RENAME whose first send replaced a file, whose names another node put back since,
// leaves the link count the mount caches for the replaced file, taken by a lookup of its other
// name after the restart, as the store holds it.
func TestAResentRenameWhoseFirstSendAppliedKeepsTheReplacedFilesCachedLinkCount(t *testing.T) {
	h := newMount(t, Config{})
	src, _ := h.create(meta.RootInode, "a")
	x, _ := h.create(meta.RootInode, "b")
	h.entry(h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: x, Name: []byte("c")}))
	h.held = true
	u := h.rename(meta.RootInode, "a", meta.RootInode, "b")
	h.drainHeld()
	h.held = false
	h.restart()
	other := meta.FS{Volume: vol}
	if err := other.Rename(&meta.Rename{SrcDir: meta.RootInode, DstDir: meta.RootInode, Src: []byte("b"), Dst: []byte("a"), Child: src, ChildMode: meta.ModeFile}, 0); err != nil {
		t.Fatal(err)
	}
	if r := h.apply(&other.Txn); r.FailedCheck != -1 {
		t.Fatal(r)
	}
	h.linkAgain(x, "b")
	h.entry(h.lookup(meta.RootInode, "c"))
	h.ok(h.resend(renameRequest(u)))
	if n, st := h.m.nodes[x], h.attr(x).Nlink; n == nil || n.attr.Nlink != st {
		t.Fatalf("the mount caches %+v, the store holds %d links", n, st)
	}
}

// linkAgain links ino as name in the root, as another node.
func (h *mount) linkAgain(ino uint64, name string) {
	a := h.attr(ino)
	other := meta.FS{Volume: vol}
	if err := other.Link(meta.RootInode, meta.RootInode, []byte(name), ino, &a, 0); err != nil {
		h.t.Fatal(err)
	}
	if r := h.apply(&other.Txn); r.FailedCheck != -1 {
		h.t.Fatal(r)
	}
}

// A resent CREATE, MKDIR or MKNOD whose first send applied answers the inode it made, not one the
// restarted daemon drew for it.
func TestAResentCreateMkdirOrMknodAnswersTheInodeItMade(t *testing.T) {
	for _, op := range []fuseproto.Opcode{fuseproto.OpCreate, fuseproto.OpMkdir, fuseproto.OpMknod} {
		h := newMount(t, Config{})
		r := fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: []byte("n"), Mode: uint32(meta.ModeFile | 0o644)}
		switch op {
		case fuseproto.OpMkdir:
			r.Mode = 0o755
		case fuseproto.OpMknod:
			r.Mode = 0o010644
		}
		h.create(meta.RootInode, "pre")
		h.mkdir(meta.RootInode, "predir")
		h.held = true
		r.Unique = h.send(r)
		if len(h.sent) != 1 {
			t.Fatalf("%d Txns for one create", len(h.sent))
		}
		h.drainHeld()
		h.held = false
		h.restart()
		e := h.entry(h.resend(r))
		h.restart()
		if l := h.entry(h.lookup(meta.RootInode, "n")); e.NodeID != l.NodeID {
			t.Errorf("resent opcode %d answered inode %#x, the entry names %#x", op, e.NodeID, l.NodeID)
		}
	}
}

// A resent CREATE answered by its first send's replay record takes the file's attributes as
// another node's change: a truncate may have cut the file since, its purge pending, so the next
// extension reads the purge entry before it writes (the truncate run's seed 10871, issue #101).
func TestAnExtensionAfterAReplayedCreateWaitsForThePurge(t *testing.T) {
	h := newMount(t, Config{})
	r := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)}
	h.create(meta.RootInode, "pre")
	h.held = true
	r.Unique = h.send(r)
	h.drainHeld()
	h.held = false
	h.restart()
	b := h.ok(h.resend(r))
	e, _ := fuseproto.DecodeEntry(b[:128])
	o, _ := fuseproto.DecodeOpen(b[128:])
	ino := e.NodeID
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{End: 1}))}})
	h.held = true
	h.write(ino, o.Fh, 0, []byte("extends"))
	if len(h.chunks) != 0 || !slices.ContainsFunc(h.reads, func(rd Read) bool { return bytes.Equal(rd.Start, key) }) {
		t.Fatalf("the extension sent %d chunk writes and reads %+v, want a read of the purge entry first", len(h.chunks), h.reads)
	}
}

// One node appends to its log with no lock, as a single writer's log does; another close of the
// file, read before the second append, commits it, and the daemon stops before the kernel has that WRITE's reply. The
// kernel resends it at the offset it first sent, and the record lands once ("a mutating request
// resent after a crash applies once", file-frontend-ops.md), as it did before the daemon moved
// O_APPEND writes to the end it knows.
func TestAResentAppendLandsOnce(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	app := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}
	h.ok(h.send(app))
	app.Offset, app.Data = 4, []byte("bbbb")
	h.unique += 2
	app.Unique = h.send(app)
	h.unique -= 4
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 9}))
	h.unique += 2
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.ok(h.resend(app))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 9}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := h.read(ino, fh, 0, 64); string(got) != "aaaabbbb" {
		t.Fatalf("the log reads %q, want %q", got, "aaaabbbb")
	}
}

// A successor, which holds the log's lock and none of its attributes, places an append past what
// its predecessor committed, reading them first, rather than at the start of the file.
func TestAnAppendAfterARestartLandsPastTheCommittedEnd(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 9}))
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 4, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 9}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := h.read(ino, fh, 0, 64); string(got) != "aaaabbbb" {
		t.Fatalf("the log reads %q, want %q", got, "aaaabbbb")
	}
}

// A CREATE of a file another node made first, resent after a restart, opens that file though the
// answer to its successor's own Txn is lost on the way, as when the metadata group's leader changes,
// and the Txn goes again; with O_EXCL, and a MKDIR, answer EEXIST, as their first sends did.
func TestAResentCreateOfAFileThatExistsOpensItThoughAnAnswerIsLost(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    fuseproto.Opcode
		flags uint32
		want  fuseproto.Errno
	}{
		{"open", fuseproto.OpCreate, 0, 0},
		{"excl", fuseproto.OpCreate, oExcl, EEXIST},
		{"excl trunc", fuseproto.OpCreate, oExcl | oTrunc, EEXIST},
		{"mkdir", fuseproto.OpMkdir, 0, EEXIST},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, _ := h.create(meta.RootInode, "f")
			h.mkdir(meta.RootInode, "warm")
			r := fuseproto.Request{Opcode: tc.op, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o644, Flags: tc.flags}
			h.held = true
			r.Unique = h.send(r)
			for len(h.sent) == 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
				h.serve()
			}
			if res := h.apply(h.sent[0].Txn); res.FailedCheck != 0 {
				t.Fatalf("the first send's Txn: %+v", res)
			}
			h.reads, h.sent = nil, nil

			h.restart()
			r.Unique = h.resend(r)
			for lost := map[uint64]bool{}; len(h.reads)+len(h.sent)+len(h.openers) > 0; h.serve() {
				if len(h.openers) > 0 {
					h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
					h.openers = nil
					continue
				}
				if len(h.reads) > 0 {
					rd := h.reads[0]
					h.reads = h.reads[1:]
					h.answerRead(rd)
					continue
				}
				s := h.sent[0]
				h.sent = h.sent[1:]
				var k meta.Key
				if s.Txn.Replay == nil || meta.DecodeKey(s.Txn.Replay, &k) != nil || lost[k.ID] {
					h.answerTxn(s)
					continue
				}
				lost[k.ID] = true
				h.apply(s.Txn)
				h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
			}
			if tc.want != 0 {
				h.errno(r.Unique, tc.want)
			} else if e := h.entry(r.Unique); e.NodeID != ino {
				t.Fatalf("the resent create answered inode %#x, want %#x", e.NodeID, ino)
			}
		})
	}
}

// A daemon away longer than its lease leaves its successor a new session, and one that dies on a
// call dies again on it when the kernel resends it. However many do, whether the call was done
// before the first died or under a later one, it answers as if done once, and leaves alone what
// another node put under a name it took away.
func TestACallResentByDaemonsThatLostTheirSessionsIsDoneOnce(t *testing.T) {
	in := func(op fuseproto.Opcode, name string) fuseproto.Request {
		return fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: []byte(name)}
	}
	with := func(r fuseproto.Request, set func(r *fuseproto.Request)) fuseproto.Request {
		set(&r)
		return r
	}
	calls := map[string]fuseproto.Request{
		"create":  with(in(fuseproto.OpCreate, "new"), func(r *fuseproto.Request) { r.Mode, r.Flags = 0o644, oExcl|1 }),
		"mkdir":   in(fuseproto.OpMkdir, "new"),
		"symlink": with(in(fuseproto.OpSymlink, "new"), func(r *fuseproto.Request) { r.NewName = []byte("x") }),
		"mknod":   with(in(fuseproto.OpMknod, "new"), func(r *fuseproto.Request) { r.Mode = uint32(meta.ModeFile | 0o644) }),
		"link":    in(fuseproto.OpLink, "new"),
		"unlink":  in(fuseproto.OpUnlink, "f"),
		"rmdir":   in(fuseproto.OpRmdir, "d"),
		"rename": with(in(fuseproto.OpRename, "f"), func(r *fuseproto.Request) {
			r.NewDir, r.NewName = meta.RootInode, []byte("moved")
		}),
	}
	for name, call := range calls {
		for kills := 1; kills <= 3; kills++ {
			// done is the daemon, by the kills before it, whose Txn is the first the store applies.
			for done := range kills {
				t.Run(fmt.Sprintf("%s/%d kills/done by daemon %d", name, kills, done+1), func(t *testing.T) {
					h := newMount(t, Config{})
					f, fh := h.create(meta.RootInode, "f")
					h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: f, Fh: fh}))
					g, _ := h.create(meta.RootInode, "g")
					h.mkdir(meta.RootInode, "d")
					r := call
					if r.Opcode == fuseproto.OpLink {
						r.OldNodeID = f
					}
					taken := string(r.Name) == "f"
					h.held = true
					for k := range kills {
						if k == 0 {
							r.Unique = h.send(r)
						} else {
							h.resend(r)
						}
						if k == done {
							h.drainHeld()
							if taken {
								h.linkAgain(g, "f")
							}
						} else if k > done {
							h.drainHeld()
						}
						h.reads, h.sent = nil, nil
						h.restartLost(r.Unique)
					}
					h.held = false
					h.ok(h.resend(r))
					if !taken {
						return
					}
					if e := h.entry(h.lookup(meta.RootInode, "f")); e.NodeID != g {
						t.Fatalf("f names %#x, not the %#x another node put there", e.NodeID, g)
					}
				})
			}
		}
	}
}
