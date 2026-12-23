package fsclient

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Two nodes append in turn under a flock, as `flock log -c 'echo >> log'` does: each record lands
// past the other's, as under an fcntl lock, the second of a hold's two too.
func TestAppendsUnderAFlockFromTwoNodesLandInTurn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	appendAt := func(h *mount, fh, owner, kernelSize uint64, recs ...string) {
		h.t.Helper()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, owner, 0, wholeFile, fuseproto.LockWrite, true)))
		for _, rec := range recs {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: kernelSize, Size: uint32(len(rec)), Data: []byte(rec), Flags: openAppend}))
			kernelSize += uint64(len(rec))
		}
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, owner, 0, wholeFile, fuseproto.LockUnlock, true)))
		h.settle()
	}
	appendAt(h, fh, 1, 0, "aaaa")
	appendAt(b, bfh, 2, 0, "bbbb")
	appendAt(h, fh, 1, 4, "cccc", "dddd")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := h.read(ino, fh, 0, 64); string(got) != "aaaabbbbccccdddd" {
		t.Fatalf("the log reads %q, want each append past the last", got)
	}
}

// A key found by a rescan after a lost Lock answer drops the kernel's attributes of the file, so
// a plain read under the lock fetches them, not only an O_APPEND write.
func TestAKeyFoundByARescanDropsTheKernelsAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.held, h.replies = true, nil
	l := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	for len(h.sent) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	s := h.sent[0]
	h.sent = h.sent[1:]
	h.apply(s.Txn)
	h.answerTxn(s)
	h.held = false
	h.serve()
	h.ok(l)
	if !h.invalidated(ino) {
		t.Fatal("a key found by a rescan after a lost Lock answer kept the kernel's attributes of the file")
	}
}

// An unlock whose commit waits behind another request holding the file's node, another process's
// extending WRITE whose alloc_end raise is in flight, sends no lock Txn before that commit.
func TestAnUnlockWhoseCommitQueuesBehindTheNodeWaits(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.held = true
	w := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 8 * core.ChunkSize, Size: 4, Data: []byte("zzzz"), PID: 3})
	if len(h.sent) == 0 {
		t.Fatal("the extending write sent no raise Txn")
	}
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	for _, s := range h.sent {
		for _, op := range s.Txn.Ops {
			var k meta.Key
			if meta.DecodeKey(op.Key, &k) == nil && k.Tag == meta.InodeLock {
				t.Fatalf("the unlock sent a lock Txn %+v while its commit waited behind the node", *s.Txn)
			}
		}
	}
	h.held = false
	for len(h.sent) > 0 {
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
		h.serve()
	}
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
	h.settle()
	h.ok(w)
	h.ok(u)
}

// An unlock waiting for its commit, which waits on the file's purge entry, is answered once the
// mount moves to a new session meanwhile, whatever that commit does: it never waits for good.
func TestAnUnlockWaitingOnItsCommitIsAnsweredAcrossANewSession(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.changedElsewhere(ino)
	h.held = true
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	if h.replied(u) || len(h.reads) == 0 {
		t.Fatalf("the unlock was answered %v before its commit's purge read %d", h.replied(u), len(h.reads))
	}
	h.m.SetSession(9, &h.out)
	h.held = false
	h.serve()
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		} else {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		}
		h.serve()
	}
	h.settle()
	if !h.replied(u) {
		t.Fatal("the unlock waits for good behind a commit the new session ended")
	}
}

// Another node commits the counter page the kernel holds, and a process of the holder's node
// writes past the size, its WRITE in flight across the holder's lock and read: the kernel
// discards the read's GETATTR answer (FUSE_I_SIZE_UNSTABLE) and serves the old page, the gap Locks
// in docs/design/cache-coherence.md leaves. With the writer holding the whole file's write lock
// around its write, the holder's lock waits for it and the read returns the commit.
func TestAWriterHoldingTheWholeFilesLockLetsALockedReadSeeTheCommit(t *testing.T) {
	for _, locked := range []bool{false, true} {
		h, k, ino := pagedFile(t, 1)
		r, w := k.Process(1), k.Process(2)
		r.Open("f", 2)
		w.Open("f", 2)
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		copy(h.data[ino], words(8, 0, 8))
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
		if locked {
			w.Lock(true)
			h.kernel(k, -1)
		}
		w.Write(sim.PageSize, words(9, sim.PageSize, 8))
		write, ok := k.Read()
		if !ok {
			t.Fatal("no WRITE sent")
		}
		r.Lock(true)
		h.kernel(k, -1)
		if !locked {
			r.Read(0, 8)
			h.kernel(k, -1)
		}
		h.frame(k, write)
		h.kernel(k, -1)
		if locked {
			w.Lock(false)
			h.kernel(k, -1)
			r.Read(0, 8)
			h.kernel(k, -1)
		}
		if fresh := bytes.Equal(r.Data, words(8, 0, 8)); fresh != locked {
			t.Errorf("writer locked %v: the read under the lock returned %x, the commit %v", locked, r.Data, fresh)
		}
	}
}

// A truncate of the file to its own size by another process of the holder's node, after another
// node's commit, leaves that commit to the lock's next holder, whether it comes after the grant,
// before it, or under the truncating process's own whole-file lock before it: the kernel takes a
// SETATTR answer's mtime without dropping pages (fuse_do_setattr, dir.c, drops them only at a size
// change), so the answer must not show the mtime the holder's GETATTR then shows. chmod, chown and
// utimes take the same kernel path.
func TestASetattrAfterACommitLeavesItToTheLocksNextHolder(t *testing.T) {
	for _, when := range []string{"after the grant", "before the grant", "under its own lock before the grant"} {
		h, k, ino := pagedFile(t, 1)
		r, c := k.Process(1), k.Process(2)
		r.Open("f", 2)
		c.Open("f", 2)
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		copy(h.data[ino], words(8, 0, 8))
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
		locked := when == "under its own lock before the grant"
		if locked {
			c.Lock(true)
			h.kernel(k, -1)
		}
		if when != "after the grant" {
			c.Truncate(sim.PageSize)
			h.kernel(k, -1)
		}
		if locked {
			c.Lock(false)
			h.kernel(k, -1)
		}
		r.Lock(true)
		h.kernel(k, -1)
		if when == "after the grant" {
			c.Truncate(sim.PageSize)
			h.kernel(k, -1)
		}
		r.Read(0, 8)
		h.kernel(k, -1)
		if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
			t.Errorf("truncate %s: the read under the lock returned %x, not the counter %x the other node committed before the grant", when, r.Data, want)
		}
	}
}

// A same-size truncate after the grant whose SETATTR answer lands while the holder's read has its
// GETATTR out hides the other node's commit when it runs under no lock: the kernel discards the
// GETATTR's answer, sent before the SETATTR answer moved attr_version, and the read goes on with
// its old page, as with a write outside the lock. Under a whole-file write lock of its own the
// truncate waits for the holder, and the read sees the commit.
func TestASetattrBesideTheLockedReadsGetattrHidesTheCommitOutsideTheLock(t *testing.T) {
	for _, locked := range []bool{false, true} {
		h, k, ino := pagedFile(t, 1)
		r, c := k.Process(1), k.Process(2)
		r.Open("f", 2)
		c.Open("f", 2)
		h.kernel(k, -1)
		r.Read(0, 8)
		h.kernel(k, -1)
		copy(h.data[ino], words(8, 0, 8))
		a := h.attr(ino)
		a.Mtime++
		h.setAttr(ino, a)
		r.Lock(true)
		h.kernel(k, -1)
		r.Read(0, 8)
		getattr, ok := k.Read()
		if !ok {
			t.Fatal("no GETATTR sent")
		}
		if locked {
			c.Lock(true)
			h.kernel(k, -1)
			h.frame(k, getattr)
			h.kernel(k, -1)
		} else {
			c.Truncate(sim.PageSize)
			setattr, _ := k.Read()
			h.frame(k, setattr)
			h.frame(k, getattr)
			h.kernel(k, -1)
		}
		if fresh := bytes.Equal(r.Data, words(8, 0, 8)); fresh != locked {
			t.Errorf("truncate locked %v: the read under the lock returned %x, the commit %v", locked, r.Data, fresh)
		}
		if locked {
			r.Lock(false)
			h.kernel(k, -1)
			c.Truncate(sim.PageSize)
			h.kernel(k, -1)
		}
	}
}

// pollLeftCommit starts an unlock's commit polling the file's purge entry, then moves the mount
// to a new session, fails the process's close EIO and releases its handle: the commit is left
// with nothing to commit, while the owner freed the file at the fence and its purge ends only
// when the purger gets to it.
func pollLeftCommit(t *testing.T) (*mount, uint64, []byte) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.changedElsewhere(ino)
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{End: 1}))}})
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	if !h.m.committing(ino) || len(h.reads) == 0 {
		t.Fatalf("the unlock started no commit reading the purge entry: committing %v, reads %d", h.m.committing(ino), len(h.reads))
	}
	h.m.SetSession(9, &h.out)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	return h, ino, key
}

// rounds answers every read and Txn the mount sent, polls included, n times.
func (h *mount) rounds(n int) {
	for range n {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
}

// A commit left with nothing to commit ends while the file's purge entry stays, whether the
// kernel still holds the file's node or has forgotten it.
func TestACommitLeftWithNothingToCommitWaitsForNoPurge(t *testing.T) {
	for _, forget := range []bool{false, true} {
		h, ino, _ := pollLeftCommit(t)
		if forget {
			h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1})
			if h.m.nodes[ino] != nil {
				t.Fatalf("node %#x kept after its FORGET", ino)
			}
		}
		h.rounds(20)
		if h.m.committing(ino) {
			t.Fatalf("forgotten %v: a commit with nothing left to commit polls the file's purge entry", forget)
		}
	}
}

// A commit left with nothing to commit, its node forgotten, ends once the purge ends.
func TestACommitOfAForgottenNodeEndsWithThePurge(t *testing.T) {
	h, ino, key := pollLeftCommit(t)
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.rounds(3)
	if h.m.committing(ino) {
		t.Fatal("the commit did not end once the purge ended")
	}
}

// A release whose commit fails tells the writer's handle (#219): a process appends under the
// whole-file lock; the unlock's commit Txn fails, here the daemon's pool refusing to encode it,
// and the unlock lets go all the same, so the next holder on any node may append over the bytes
// the size never claimed. A READ through the writer's handle then fails rather than serve the
// log without them, and its next fsync reports the loss.
func TestAReleaseWhoseCommitFailsTellsTheWritersHandle(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.held = true
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.held = false
	if len(h.sent) != 1 || len(h.reads) != 0 {
		t.Fatalf("the unlock sent %d Txns and %d reads, want its commit's Txn", len(h.sent), len(h.reads))
	}
	h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
	h.sent = nil
	h.serve()
	h.ok(u)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}), EIO)
}

// A release whose commit's buffered flush fails tells the writer's handle too, not only the
// file's other handles: the commit, a request with no process behind it, takes no report.
func TestAReleaseWhoseFlushFailsTellsTheWritersHandle(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, []byte("lost")))
	h.held = true
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.held = false
	if len(h.chunks) != 1 {
		t.Fatalf("the unlock's commit sent %d chunk writes", len(h.chunks))
	}
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.chunks = nil
	h.serve()
	h.ok(u)
	h.errno(h.sync(fuseproto.OpFsync, ino, fh), ENOSPC)
}

// A release whose commit failed gives up the node's claim on the size its writes reached: the
// next holder, on another node, appends at the committed size, and the writer's next hold
// appends after it, with no byte of the lost record between them. Planted releaseForgetsLoss, the
// writer's node still commits its claim (the recall model's neg-release-forgets-loss).
func TestALostReleaseLeavesNoFragmentBetweenTheNextHoldersAppends(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.releaseForgetsLoss = planted
		ino, fh := h.create(meta.RootInode, "log")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
		h.held = true
		u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		h.held = false
		h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
		h.sent = nil
		h.serve()
		h.ok(u)
		appendAt := func(h *mount, fh, owner, kernelSize uint64, rec string) {
			h.t.Helper()
			h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, owner, 0, wholeFile, fuseproto.LockWrite, false)))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: kernelSize, Size: uint32(len(rec)), Data: []byte(rec), Flags: openAppend}))
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, owner, 0, wholeFile, fuseproto.LockUnlock, false)))
			h.settle()
		}
		appendAt(b, bfh, 2, 0, "bb")
		appendAt(h, fh, 1, 4, "cc")
		b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		if got := b.read(ino, bfh, 0, 64); (string(got) == "bbcc") == planted {
			t.Fatalf("planted %v, the log reads %q; the next holders' appends with no lost bytes between them are \"bbcc\"", planted, got)
		}
	}
}

// A release whose commit failed shows the committed size from then on, as file-frontend.md's
// "Errors after acknowledgment" decides for a let-go loss: the kernel is told to drop the
// attributes that showed the lost append, and a GETATTR answers the size the store holds.
//  1. A process appends four bytes under the whole-file lock; the kernel holds the size 4.
//  2. Its unlock's commit Txn fails, and the lock lets go all the same.
//  3. The node answers the file's size.
func TestALostReleaseShowsTheCommittedSize(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
	h.held = true
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.held, h.replies = false, h.replies[:0]
	h.m.TxnDone(&h.ctx, h.sent[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
	h.sent = nil
	h.serve()
	h.ok(u)
	if !h.invalidated(ino) {
		t.Fatal("the kernel keeps the attributes showing the lost append's size")
	}
	if got := h.getattrSize(ino); got != 0 {
		t.Fatalf("the file shows size %d after its append was lost, want the committed 0", got)
	}
}

// A read the kernel sends the daemon under a lock with no attribute fetch first, a direct handle's
// READ or a COPY_FILE_RANGE from the file, finds what the lock's previous holder on another node let
// go of, though the holder's node took the file's size before that holder wrote (issue #270);
// planted lockKeepsSize, the grant leaves the daemon's own size and the read stops short.
func TestAReadUnderTheLockWithNoGetattrSeesThePreviousHoldersRelease(t *testing.T) {
	for _, c := range []struct {
		op      fuseproto.Opcode
		planted bool
	}{{fuseproto.OpRead, false}, {fuseproto.OpCopyFileRange, false}, {fuseproto.OpRead, true}, {fuseproto.OpCopyFileRange, true}} {
		op := c.op
		h := newMount(t, Config{})
		h.m.plant.lockKeepsSize = c.planted
		ino, fh := h.create(meta.RootInode, "counter")
		dst, dfh := h.create(meta.RootInode, "copy")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
		b.ok(b.write(ino, bfh, 0, words(1, 0, 8)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
		b.settle()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		var got []byte
		if op == fuseproto.OpRead {
			got = h.read(ino, fh, 0, 8)
		} else {
			h.ok(h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: fh, OutNodeID: dst, OutFh: dfh, Length: 8}))
			got = h.read(dst, dfh, 0, 8)
		}
		if fresh := bytes.Equal(got, words(1, 0, 8)); fresh == c.planted {
			t.Errorf("opcode %d, lockKeepsSize %v: under the lock the file reads %x, the previous holder's %x", op, c.planted, got, words(1, 0, 8))
		}
	}
}

// An open of the file on the holder's node, its attributes read before the previous holder let
// go and answered after the grant, leaves the read under the lock to fetch them again.
func TestAnOpenFetchedBeforeTheGrantLeavesTheLockedReadToFetch(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "counter")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	rds, kvs := h.reads, make([][]meta.KV, len(h.reads))
	for i, rd := range rds {
		kvs[i] = h.scanNow(rd)
	}
	h.reads, h.held = nil, false
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.write(ino, bfh, 0, words(1, 0, 8)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, kvs[i], &h.out)
	}
	h.serve()
	h.ok(open)
	if got := h.read(ino, fh, 0, 8); !bytes.Equal(got, words(1, 0, 8)) {
		t.Errorf("under the lock the file reads %x, not the previous holder's %x", got, words(1, 0, 8))
	}
}

// A successor adopting a mount whose process holds a log's lock settles the key it finds while
// the holder's kernel has a GETATTR in hand, the revalidation of its read of the log under the
// lock: the kernel takes that answer, so its read goes on with the size the other node's append,
// let go of before the grant, and its own reached. Planted keyDropsAsked, the settle drops the
// kernel's attributes, which makes it discard the answer and read on with the size it held
// (issue #321).
func TestASettleKeepsTheAnswerOfAnAttributeRequestInHand(t *testing.T) {
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "log")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
		b.settle()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 9}))
		h.held = true
		h.successor(h.m.Handles(nil), h.m.Locks(nil))
		h.m.plant.keyDropsAsked = planted
		h.replies = nil
		g := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
		h.held = false
		reads := h.reads
		h.reads = nil
		for _, rd := range reads {
			h.answerRead(rd)
			h.serve()
		}
		_, _, a, err := fuseproto.DecodeAttrOut(h.ok(g))
		if taken := err == nil && a.Size == 8 && !h.invalidated(ino); taken == planted {
			t.Errorf("keyDropsAsked %v: the read's revalidation answers size %d (%v), dropped by the settle %v; want 8, taken", planted, a.Size, err, h.invalidated(ino))
		}
	}
}

// A live grant on a node whose kernel has one process's GETATTR answer written but not yet
// applied (the requesting thread applies it when it wakes: fuse_do_getattr) and another
// process's GETATTR in hand. The first answer carries the size from before the previous holder
// let go. The grant must still write an inval after that answer, so the kernel discards it
// however late its thread wakes; otherwise the woken thread installs the old size with a fresh
// timeout and the second answer, sent before that, is the one discarded (attr_version), so the
// holder reads without the previous holder's writes.
func TestAGrantDropsAnAnswerWrittenBeforeTheKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	// P1's stat, answered before B's appends are let go of: size 0, a timeout.
	g1 := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, PID: 11})
	valid, validNsec, a1, err := fuseproto.DecodeAttrOut(h.ok(g1))
	if err != nil || a1.Size != 0 || valid == 0 && validNsec == 0 {
		t.Fatalf("P1's answer %+v valid %d.%d %v: want size 0 with a timeout", a1, valid, validNsec, err)
	}
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()

	h.replies = nil
	h.held = true
	g2 := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh, PID: 12})
	attrReads := h.reads
	h.reads = nil
	l := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	h.ok(l)
	dropped := h.invalidated(ino)
	h.reads = append(h.reads, attrReads...)
	h.settle()
	h.held = false
	_, _, a2, err := fuseproto.DecodeAttrOut(h.ok(g2))
	if err != nil || a2.Size != 4 {
		t.Fatalf("P2's answer %+v %v, want size 4", a2, err)
	}
	if !dropped {
		t.Errorf("the grant wrote no inval after P1's answer of size 0, so P1's late-woken thread installs size 0 under the lock")
	}
}

// A GETATTR in hand at a live grant whose fetch the MetaStore served before the previous holder
// let go, its answer arriving after the key: the holder's SETLKW was read first and polled the key
// while B held it, so no request read after the GETATTR's fetch makes it stale. Whether or not the
// grant spares the kernel's attributes for it, the answer must be fetched again after the key.
func TestAnAnswerInHandAtAPolledGrantIsFetchedAfterTheKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.replies = nil
	h.held = true
	l := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	polls := h.reads
	h.reads = nil
	g := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh, PID: 12})
	attrReads := h.reads
	h.reads = polls
	served := make([][]meta.KV, len(attrReads))
	for i, rd := range attrReads {
		served[i] = h.scanNow(rd)
	}
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	answered := func() bool {
		return slices.ContainsFunc(h.replies, func(r []byte) bool { return binary.LittleEndian.Uint64(r[8:]) == l })
	}
	for !answered() && h.pollOnce() {
	}
	h.ok(l)
	dropped := h.invalidated(ino)
	for i, rd := range attrReads {
		h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
	}
	h.serve()
	h.settle()
	h.held = false
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(g))
	if err != nil || a.Size != 4 {
		t.Errorf("the GETATTR in hand at the grant answers size %d (%v), the grant dropped the kernel's attributes %v; want 4", a.Size, err, dropped)
	}
}
