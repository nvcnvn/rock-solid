package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// mappedAt is the kernel's writeback of a page a program dirtied through a mapping: it goes through any handle of the file that can write, with
// FUSE_WRITE_CACHE and no open flags (fuse_writepage_args_setup).
func mappedAt(ino, fh, off uint64) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: pieceLen, Data: words(7, int64(off), pieceLen), OpFlags: fuseproto.WriteCache}
}

// An O_DIRECT write of a ring fails, and the kernel writes a mapped page back through the same handle before its truncate to the size it holds
// comes, whose caller can't be told. The truncate takes nothing of what another node committed past that size, as without the mapped page.
func TestAMappedPageWrittenBackBeforeAnUndoingCutsNothingCommitted(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		h, b, ino, fh, bfh := sharedRanges(t)
		b.ok(b.write(ino, bfh, 8*pieceLen, words(9, 0, pieceLen)))
		b.ok(b.datasync(ino, bfh))
		h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen)}, 0, 1)
		if mapped {
			h.ok(h.send(mappedAt(ino, fh, 0)))
		}
		if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != int32(EIO) || size != 9*pieceLen {
			t.Errorf("a mapped page written back: %t: answered %d, and the file has %d bytes, not the %d another node committed", mapped, errno, size, 9*pieceLen)
		}
	}
}

// As above, with every WRITE refused for a lock left behind, through a handle whose earlier direct write succeeded.
func TestAMappedPageRefusedForALeftLockKeepsTheHandleDirect(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		h := newMount(t, Config{})
		h.ctx.Now = 1
		lock, lfh := h.create(meta.RootInode, "lock")
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
		h.close(ino, fh, 0)
		h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
		h.m.SetSession(8, &h.out)
		h.serve()
		fh = h.openAs(ino, 2|openDirect).Fh
		b := otherNode(h)
		b.m.cfg.Session = 9
		bfh := b.open(ino).Fh
		b.ok(b.write(ino, bfh, pieceLen, words(9, 0, pieceLen)))
		b.ok(b.datasync(ino, bfh))
		h.errno(h.send(directAt(ino, fh, pieceLen)), EIO)
		if mapped {
			h.errno(h.send(mappedAt(ino, fh, 0)), EIO)
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: lock, Fh: lfh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
		if errno, size := h.cut(ino, fh, pieceLen, CallUnknown); errno != int32(EIO) || size != 2*pieceLen {
			t.Errorf("a mapped page refused: %t: answered %d, and the file has %d bytes, not the %d another node committed", mapped, errno, size, 2*pieceLen)
		}
	}
}

// A daemon dies once its LINK of f landed, and the kernel sends it again to the successor while a process there fsyncs a write past the end and
// writes on inside the file. The LINK holds no lock of f, and its answer comes before the fsync's. The fsync stored the size, so another node's
// lower truncate since shows to a process that opens f here.
func TestALinkAnsweredFromItsRecordBesideAnFsyncLeavesNoClaim(t *testing.T) {
	for _, linked := range []bool{false, true} {
		h, other, ino, fh := writtenPast(t)
		h.ok(h.datasync(ino, fh))
		link := fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
		link.Unique = h.send(link)
		h.ok(link.Unique)
		h.crash()
		h.held = true
		var relink []TxnSend
		if linked {
			h.resend(link)
			h.settleToTxn()
			relink = h.takeSent()
		}
		h.held = false
		h.ok(h.write(ino, fh, 8192, pattern(4096)))
		h.held = true
		sync := h.sync(fuseproto.OpFsync, ino, fh)
		for len(h.sent) == 0 && h.stepOnce() {
		}
		commit := h.takeSent()
		if len(commit) != 1 || linked && len(relink) != 1 {
			t.Fatalf("%d Txns of the fsync, %d of the link", len(commit), len(relink))
		}
		w := h.write(ino, fh, 0, pattern(512))
		h.landChunks()
		h.ok(w)
		for _, s := range relink {
			h.answerTxn(s)
			h.serve()
			for len(h.reads) > 0 {
				h.stepOnce()
			}
		}
		h.answerTxn(commit[0])
		h.serve()
		for h.stepOnce() {
		}
		h.held = false
		h.ok(sync)
		other.resize(ino, 1000)
		h.open(ino)
		if size := h.sizeAnswered(ino); size != 1000 {
			t.Errorf("a LINK answered meanwhile: %t: after another node cut the file to 1000 an open shows %d", linked, size)
		}
	}
}

// The rules of claim that no test held: each passes here, and fails with its rule taken out.

// The mount's session ends between a commit's landing and its answer, with a write counted meanwhile past the size it stored. That write is lost
// and its handle told, so the answer leaves the node no claim on it (cutTo's cut of since): a commit of the next session would grow the file.
func TestAnAnswerAfterTheSessionsEndBringsBackNoClaim(t *testing.T) {
	h, _, ino, fh := writtenPast(t)
	h.held = true
	h.sync(fuseproto.OpFsync, ino, fh)
	h.settleToTxn()
	commit := h.takeSent()[0]
	w := h.write(ino, fh, 8192, pattern(1000))
	h.landChunks()
	h.ok(w)
	var landed meta.Result
	if err := h.s.Apply(commit.Txn, &landed); err != nil {
		t.Fatal(err)
	}
	h.m.SetSession(8, &h.out)
	h.serve()
	h.m.TxnDone(&h.ctx, commit.Token, &landed, nil, &h.out)
	h.serve()
	h.held = false
	fh = h.open(ino).Fh
	if size := h.sizeAnswered(ino); size != 8192 {
		t.Errorf("the node shows %d bytes of a file of 8192, after its session took the write past them", size)
	}
	h.errno(h.datasync(ino, fh), EIO)
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.datasync(ino, fh))
	if size := h.attr(ino).Size; size != 8192 {
		t.Errorf("an fsync of the next session makes the file %d bytes, not 8192", size)
	}
}

// A size stored covers the answered writes but not the end of a synced one, whose commit is to come: a lower size since leaves a crash no answered
// write to lose.
func TestASizeThatCoversTheAnsweredWritesEndsTheirClaimAlone(t *testing.T) {
	c := claim{written: 200, acked: 100, wctime: 3}
	if got := c.past(150); got != (claim{written: 200, wctime: 3}) {
		t.Errorf("a stored size of 150 leaves %+v of %+v", got, c)
	}
}

// Another node renames a file, writes it and closes it while its maker's CREATE is being answered, and no process here looked at the new name. The
// CREATE answers with what the registration of its open read, so an append through its handle goes behind the other node's bytes.
func TestACreateShowsTheCloseItsRegistrationRead(t *testing.T) {
	h := newMount(t, Config{})
	u, ino, heard := h.making(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1})
	other := h.another()
	other.ok(other.rename(meta.RootInode, "f", meta.RootInode, "g"))
	other.entry(other.lookup(meta.RootInode, "g"))
	fh := other.open(ino).Fh
	other.ok(other.write(ino, fh, 0, pattern(4096)))
	other.ok(other.sync(fuseproto.OpFlush, ino, fh))
	heard()
	h.settle()
	if size := h.entry(u).Attr.Size; size != 4096 {
		t.Errorf("the create is answered with size %d after its open's registration read 4096", size)
	}
}

// As TestAWriteAfterAToldLossChangesTheState, with no fsync before the write: that test's fsync commits what the file owes, so its write changes the
// state with or without the rule (count's owed).
func TestAWriteBeforeAnyFsyncOfAToldLossChangesTheState(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.datasync(ino, fh))
	h.ok(h.write(ino, fh, 4096, words(2, 0, 4096)))
	h.crash()
	heard := func() bool {
		return slices.ContainsFunc(h.m.Unreported(nil), func(l Unreported) bool { return l == Unreported{ino, Heard} })
	}
	if !heard() {
		t.Fatal("the state does not say that each handle is to hear of all that is lost")
	}
	h.m.changed = false
	h.ok(h.write(ino, fh, 0, words(3, 0, 4096)))
	if heard() || !h.m.changed {
		t.Errorf("the write is answered; the state says that each handle heard of all that can be lost: %t, it is written anew: %t", heard(), h.m.changed)
	}
}

// Recordings after a truncate whose mount gave up on its answer, which the check of models/recall is to refuse (lateCut is the right run). Checked by
// scripts/conform.sh FILE.trace, with CONFORM_DIR set here. It takes the first: the store refuses a truncate built before a commit, which moves the mtime.
func TestReviewPlantsOfALateTruncate(t *testing.T) {
	start := [][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {8, stepOpening, 0, 0}, {8, stepOpened, 0, 0},
		{7, stepSent, 128, 0}, {7, stepWrote, 128, 1}, {7, stepCommit, 128, 0}, {7, stepCommitted, 128, 0},
		{7, stepTruncate, 64, 128}, {7, stepUnanswered, stepTruncate, 0},
	}
	commits := func(n, to, was uint64) [][4]uint64 {
		return [][4]uint64{{n, stepSent, 64, 0}, {n, stepWrote, 64, 1}, {n, stepCommit, to, was}, {n, stepCommitted, to, 0}}
	}
	for name, steps := range map[string][][4]uint64{
		"after-its-own-commit":   slices.Concat(commits(7, 128, 128), commits(8, 64, 64)),
		"after-its-own-truncate": slices.Concat([][4]uint64{{7, stepTruncate, 96, 128}, {7, uint64(trace.FileTruncated), 96, 0}}, commits(8, 64, 64)),
	} {
		written(slices.Concat(start, steps)).write(t, "recall-review-late-"+name)
	}
}
