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

const wholeFile = 1<<63 - 1

var le = binary.LittleEndian

// lk is a lock request of owner on ino through fh: bytes [start, end] of typ, a flock when flock.
func lk(op fuseproto.Opcode, ino, fh, owner uint64, start, end uint64, typ uint32, flock bool) fuseproto.Request {
	r := fuseproto.Request{Opcode: op, NodeID: ino, Fh: fh, LockOwner: owner, PID: uint32(owner), Lock: fuseproto.Lock{Start: start, End: end, Type: typ, PID: uint32(owner)}}
	if flock {
		r.OpFlags = fuseproto.LockFlock
	}
	return r
}

// otherNode is a second node's machine over h's store, under session 8, its requests numbered above those
// of the machines made before it, as the session's one kernel numbers them.
func otherNode(h *mount) *mount {
	h.others++
	other := *h
	other.unique += h.others << 20
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	other.m.left = meta.SessionLease
	other.m.node(meta.RootInode).attr = rootAttr
	return &other
}

// pollOnce answers a polled Read h holds, as the mount would after PurgePoll, and what follows
// from it but polls; false when h holds none.
func (h *mount) pollOnce() bool {
	i := slices.IndexFunc(h.reads, func(rd Read) bool { return rd.Poll })
	if i < 0 {
		return false
	}
	rd := h.reads[i]
	h.reads = slices.Delete(h.reads, i, i+1)
	h.held = true
	h.answerRead(rd)
	h.serve()
	h.settle()
	return true
}

// settle answers every Read h holds but polls, and every Txn, until only polls are left.
func (h *mount) settle() {
	for {
		if i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll }); i >= 0 {
			rd := h.reads[i]
			h.reads = slices.Delete(h.reads, i, i+1)
			h.answerRead(rd)
		} else if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		} else {
			return
		}
		h.serve()
	}
}

func lockKeys(h *mount, ino uint64) []meta.Key {
	var r meta.ScanResult
	from, to := h.m.bound(nil, ino, meta.InodeLock), h.m.bound(nil, ino, meta.InodeLock+1)
	if err := h.s.Scan(from, to, 100, &r); err != nil {
		h.t.Fatal(err)
	}
	var ks []meta.Key
	for _, kv := range r.KVs {
		var k meta.Key
		if err := meta.DecodeKey(kv.Key, &k); err != nil {
			h.t.Fatal(err)
		}
		if k.Session != 0 {
			ks = append(ks, k)
		}
	}
	return ks
}

func TestSharedAndExclusiveLocksFromTwoNodes(t *testing.T) {
	for _, flock := range []bool{true, false} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "db")
		b := otherNode(h)
		bfh := b.open(ino).Fh

		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, flock)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, flock)))
		b.errno(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, flock)), EAGAIN)
		// A flock's failed conversion lost the shared lock, as on Linux.
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, flock)))
		h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)), EAGAIN)
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, flock)))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		b.errno(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, flock)), EAGAIN)
		if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Mode&^meta.LockFlock != meta.LockExclusive || ks[0].Session != 7 {
			t.Fatalf("flock %v: lock keys %+v, want session 7's exclusive alone", flock, ks)
		}
		if h.m.LocksRefused() != 1 || b.m.LocksRefused() != 2 {
			t.Fatalf("flock %v: locks refused by another session %d and %d, want 1 and 2", flock, h.m.LocksRefused(), b.m.LocksRefused())
		}
		_, body := b.reply(b.send(lk(fuseproto.OpGetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, flock)))
		if got := (fuseproto.Lock{Start: le.Uint64(body), End: le.Uint64(body[8:]), Type: le.Uint32(body[16:])}); got.Type != fuseproto.LockWrite || got.Start != 0 || got.End != wholeFile {
			t.Fatalf("flock %v: GETLK against another node's exclusive lock answered %+v", flock, got)
		}
	}
}

func TestAModeConversionIsOneTxn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	for _, typ := range []uint32{fuseproto.LockWrite, fuseproto.LockRead} {
		h.txns = nil
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, typ, true)))
		if len(h.txns) != 1 {
			t.Fatalf("a conversion to %d sent %d Txns", typ, len(h.txns))
		}
		if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Mode&^meta.LockFlock != lockMode(typ) {
			t.Fatalf("after a conversion to %d the keys are %+v", typ, ks)
		}
	}
}

func TestTwoOwnersOnOneNodeConflictWithoutATxn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	// SQLite's rollback journal: a SHARED range, then the RESERVED byte, which another owner's
	// read of that byte conflicts with.
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+1, 1<<30+1, fuseproto.LockWrite, false)))
	h.txns = nil
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+1, 1<<30+1, fuseproto.LockRead, false)), EAGAIN)
	if len(h.txns) != 0 {
		t.Fatalf("a conflict between two owners of one node sent %d Txns", len(h.txns))
	}
	_, body := h.reply(h.send(lk(fuseproto.OpGetlk, ino, fh, 2, 1<<30+1, 1<<30+1, fuseproto.LockRead, false)))
	if typ, pid := le.Uint32(body[16:]), le.Uint32(body[20:]); typ != fuseproto.LockWrite || pid != 1 {
		t.Fatalf("GETLK against owner 1 answered type %d of process %d", typ, pid)
	}
	// Dropping the RESERVED byte leaves owner 1 its SHARED range: the file's key shared.
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+1, 1<<30+1, fuseproto.LockUnlock, false)))
	if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Mode&^meta.LockFlock != meta.LockShared {
		t.Fatalf("owner 1 holding only a read range leaves keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Mode&^meta.LockFlock != meta.LockShared {
		t.Fatalf("owner 2 still reading leaves keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("no owner holding anything leaves keys %+v", ks)
	}
}

// Owners of one node conflict by their ranges, as on a local file system: a reader takes SQLite's
// SHARED range beside a writer holding the RESERVED byte (lock2-1.3, syscall-5.1.2), and a WAL
// connection's shm locks of disjoint bytes go beside each other's (wal.test, walro.test, wal5.test).
func TestOwnersOfOneNodeConflictByRange(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 1<<30+1, 1<<30+1, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+2, 1<<30+511, fuseproto.LockRead, false)))
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 1<<30+1, 1<<30+1, fuseproto.LockRead, false)), EAGAIN)
}

// A SETLKW waiting behind another owner's lock, on this node or another, is a process waiting by
// design, not a request the mount is slow on: Oldest, which status names past SlowInHand, skips it.
func TestOldestSkipsASetlkwWaitingForItsHolder(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ctx.Now += 5
	h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, true))
	h.ctx.Now += 60_000_000
	if op, since := h.m.Oldest(); op != "" {
		t.Fatalf("a SETLKW waiting for owner 1: oldest %q since %d, want none", op, since)
	}
	b.held = true
	b.send(lk(fuseproto.OpSetlkw, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, true))
	b.settle()
	b.pollOnce()
	if op, since := b.m.Oldest(); op != "" {
		t.Fatalf("a SETLKW refused by another session's key: oldest %q since %d, want none", op, since)
	}
}

func TestABlockingLockIsGrantedOnceItsHolderReleasesOrIsFenced(t *testing.T) {
	for _, fence := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))

		// A local waiter on the same node waits in memory, behind owner 1.
		h.held = true
		local := h.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, true))
		if len(h.reads)+len(h.sent) != 0 {
			t.Fatalf("fence %v: a waiter behind a local owner sent %d reads and %d Txns", fence, len(h.reads), len(h.sent))
		}
		h.held = false

		b.held = true
		u := b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, true))
		b.settle()
		for range 3 {
			if !b.pollOnce() {
				t.Fatalf("fence %v: a blocked SETLKW polls no more while its holder lives", fence)
			}
		}
		if fence {
			b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 1, Next: 9, Live: []uint64{8}})
			if !b.pollOnce() {
				t.Fatalf("a blocked SETLKW stops polling once its holder is fenced but not acknowledged")
			}
			b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
		} else {
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, true)))
			h.ok(local)
			h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockUnlock, true)))
		}
		if !b.pollOnce() {
			t.Fatalf("fence %v: the SETLKW stopped polling before its grant", fence)
		}
		b.ok(u)
		if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Session != 8 || ks[0].Mode&^meta.LockFlock != meta.LockExclusive {
			t.Fatalf("fence %v: the waiter's grant left keys %+v", fence, ks)
		}
	}
}

func TestAnInterruptedBlockingLockAnswersEINTR(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	local := h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: local})
	h.errno(local, EINTR)

	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.held = true
	u := b.send(lk(fuseproto.OpSetlkw, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false))
	b.settle()
	b.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
	if !b.pollOnce() {
		t.Fatal("the interrupted SETLKW's poll is gone")
	}
	b.errno(u, EINTR)
	if b.m.Pending() != 0 {
		t.Fatalf("an interrupted SETLKW left %d requests in hand", b.m.Pending())
	}
}

func TestACloseReleasesItsOwnersLocks(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 5, 9, fuseproto.LockWrite, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 2}))
	if ks := lockKeys(h, ino); len(ks) != 1 {
		t.Fatalf("a close by another process released owner 1's lock: keys %+v", ks)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("owner 1's close left keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: 3, OpFlags: fuseproto.ReleaseFlockUnlock}))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the last close of a flock's file left keys %+v", ks)
	}
}

// A lock that gives the session its key drops the kernel's pages and attributes of the file, as
// another node may have written it since the kernel read them, and of no other file open on the
// node (#128); one taken under the key held drops nothing.
func TestALockTakingTheKeyDropsTheKernelsCacheOfTheFile(t *testing.T) {
	h := newMount(t, Config{})
	chunk, _ := h.create(meta.RootInode, "db001")
	ino, fh := h.create(meta.RootInode, "db")
	h.replies = nil
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 0, fuseproto.LockRead, false)))
	if !h.invalidated(ino) || h.invalidated(chunk) {
		t.Fatalf("a lock taking the key dropped the kernel's cache of the file %v, of another open file %v", h.invalidated(ino), h.invalidated(chunk))
	}
	h.replies = nil
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, 0, fuseproto.LockRead, false)))
	if h.invalidated(ino) {
		t.Fatal("a lock under the key held dropped the kernel's cache")
	}
}

// successor replaces h's daemon by one that adopts handles hs and locks ls, as a restart does.
func (h *mount) successor(hs []Handle, ls []Lock) {
	h.reads, h.sent = nil, nil
	p, as := plants{freesFirst: h.m.plant.settleFreesFirst, lockNoWriter: h.m.plant.lockNoWriter, adoptedTrusted: h.m.plant.adoptedTrusted, lockKeepsPages: h.m.plant.lockKeepsPages}, h.m.Appends(nil)
	inc := h.m.inc
	lost := h.m.Unreported(nil)
	h.m = New(h.m.cfg)
	h.m.plant = p
	h.m.left = meta.SessionLease
	h.m.nextFh, h.m.lockVal, h.m.inc, h.m.incAt = 1<<40, []byte{1}, max(inc, 1)+1, 2
	h.m.adoptAppends(as)
	h.m.adopt(hs, &h.out)
	h.m.adoptUnreported(lost)
	h.m.adoptLocks(ls, &h.out)
	h.serve()
}

// A successor knows its predecessor's lock owners: one of its own owners and another node are
// refused while the old owner holds, and the old owner's close frees the key.
func TestASuccessorKeepsItsPredecessorsLocks(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.m.changed = false
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	if !h.m.changed {
		t.Fatal("a lock left the state to write unchanged")
	}
	h.successor(h.m.Handles(nil), h.m.Locks(nil))

	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, true)), EAGAIN)
	b := otherNode(h)
	b.errno(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, true)), EAGAIN)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the adopted owner's close left keys %+v", ks)
	}
}

// An unlock whose Txn applied before the daemon stopped, unanswered, leaves its owner holding at
// the successor until the kernel sends it again, and that resent unlock frees the key, which the
// successor's own reading of the keys had taken again.
func TestASuccessorSettlesAnUnlockItsPredecessorLeftInFlight(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.held = true
	unlock := lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)
	unlock.Unique = h.send(unlock)
	h.drainHeld()
	h.held = false
	h.successor(hs, ls)

	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)), EAGAIN)
	h.ok(h.resend(unlock))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the resent unlock left keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
}

// A close answered while its release of the owner's locks is in flight lists the owner no more,
// and the successor frees the key the release did not.
func TestASuccessorFreesTheKeyOfAReleaseLeftInFlight(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	h.held = false
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the successor left keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
}

// As NFS does for data under a lock, a release or downgrade commits the file's writes before the
// key weakens: a write under a lock on one node, unlocked, reads back on another that takes the
// lock, with no fsync or close between.
func TestAReleaseCommitsTheFilesWritesFirst(t *testing.T) {
	for _, typ := range []uint32{fuseproto.LockUnlock, fuseproto.LockRead} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "db")
		b := otherNode(h)
		bfh := b.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 0, []byte("hello")))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, typ, false)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
		// The kernel, its attributes dropped by the lock, asks for them before it reads.
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		if got := b.read(ino, bfh, 0, 5); string(got) != "hello" {
			t.Fatalf("lock type %d: the other node read %q after the release", typ, got)
		}
	}
}

// A SETLKW held out by another session reads the keys again after PurgePoll, then twice as long
// each time up to LockPollMax, and after PurgePoll again once the session table changes.
func TestABlockedSetlkwBacksOffItsRescan(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	b.held = true
	b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, true))
	b.settle()
	after := func() core.Tick {
		t.Helper()
		i := slices.IndexFunc(b.reads, func(rd Read) bool { return rd.Poll })
		if i < 0 {
			t.Fatal("the blocked SETLKW polls no more")
		}
		return max(PurgePoll, b.reads[i].After)
	}
	for _, want := range []core.Tick{PurgePoll, 2 * PurgePoll, 4 * PurgePoll, 8 * PurgePoll, 16 * PurgePoll, LockPollMax, LockPollMax} {
		if got := after(); got != want {
			t.Fatalf("the SETLKW waits %d to look again, want %d", got, want)
		}
		b.pollOnce()
	}
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{7, 8}})
	b.pollOnce()
	if got := after(); got != PurgePoll {
		t.Fatalf("after the session table changed the SETLKW waits %d, want %d", got, PurgePoll)
	}
}

// A Mount sends each polled Read once its own wait is over, and re-arms its timer for the next.
func TestAMountHoldsEachPolledReadForItsOwnWait(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20}, 1)
	out := &MountOutput{}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	mapMount(ctx, g, out)
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: 2, Tag: meta.InodeLock})
	armed := func() core.Tick {
		t.Helper()
		i := slices.IndexFunc(out.Actions, func(a core.Action) bool { return a.Kind == core.ActSetTimer && a.Timer == PollTimer })
		if i < 0 {
			t.Fatal("no poll timer armed")
		}
		return out.Actions[i].At
	}
	out.Reset()
	g.out = out
	g.read(ctx, Read{Token: 1, Start: key, End: append(slices.Clone(key), 0), Limit: 1, Poll: true, After: 5 * PurgePoll})
	g.read(ctx, Read{Token: 2, Start: key, End: append(slices.Clone(key), 0), Limit: 1, Poll: true})
	if at := armed(); at != 1+5*PurgePoll {
		t.Fatalf("first armed at %d", at)
	}
	out.Actions = slices.DeleteFunc(out.Actions, func(a core.Action) bool { return a.Kind == core.ActSetTimer && a.At == 1+5*PurgePoll })
	if at := armed(); at != 1+PurgePoll {
		t.Fatalf("a shorter wait re-armed the timer at %d", at)
	}
	ctx.Now = 1 + PurgePoll
	out.Reset()
	g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: PollTimer}, out)
	if len(g.polls) != 1 || g.polls[0].token != 1 || armed() != 1+5*PurgePoll {
		t.Fatalf("after the first wait %d polls are held, the next armed at %d", len(g.polls), armed())
	}
}

// A lock request that finds the session's key naming another daemon, as a dead predecessor's late
// Put leaves it, and fails to rewrite it, leaves the next request of the key's mode to rewrite it
// rather than rely on it.
func TestAKeyNamingAnotherDaemonIsRewrittenAfterAFailedRewrite(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "db")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeLock, Mode: meta.LockShared, Session: 7})
	foreign := []byte{0, 0, 0, 0, 0, 0, 0, 9}
	h.apply(&meta.Txn{Ops: []meta.Op{{Kind: meta.OpPut, Key: k, Value: foreign}}})

	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)), EAGAIN)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 4, 0, wholeFile, fuseproto.LockRead, false)))
	var r meta.ScanResult
	if err := h.s.Scan(k, append(bytes.Clone(k), 0), 1, &r); err != nil || len(r.KVs) != 1 || bytes.Equal(r.KVs[0].Value, foreign) {
		t.Fatalf("the session's key after a shared lock relied on it: %+v, %v", r.KVs, err)
	}
}

// A daemon writes its state before its pass's Txns leave, so a lock Txn in flight when it stops
// has its file listed: the successor frees the key the Txn took although the kernel's resend of
// the request is interrupted while it waits behind that settling.
func TestASuccessorSettlesTheKeyOfAnInterruptedResend(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	req := lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)
	req.Unique = h.send(req)
	rd := h.reads[0]
	h.reads = h.reads[1:]
	h.answerRead(rd)
	h.serve()
	if len(h.sent) != 1 {
		t.Fatalf("the lock sent %d Txns, want its Lock", len(h.sent))
	}
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	h.drainHeld()
	if ks := lockKeys(h, ino); len(ks) != 1 {
		t.Fatalf("the Lock Txn left keys %+v", ks)
	}
	h.successor(hs, ls)
	u := h.resend(req)
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: u})
	h.errno(u, EINTR)
	h.settle()
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the successor left keys %+v", ks)
	}
	b := otherNode(h)
	b.held = false
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
}

// An unlock lets go of its owner's lock though the session lost its key, as when the fence freed
// it for another node before the mount learnt of it, the close's own unlock included: a mount that
// kept the lock would, once it learns of the fence, keep it as left with no process relying on it.
func TestAnUnlockLetsGoThoughTheSessionLostItsKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	for owner := range uint64(2) {
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, owner+1, 0, wholeFile, fuseproto.LockRead, false)))
	}
	hs, ls := h.m.Handles(nil), h.m.Locks(nil)
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	h.successor(hs, ls)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 2}))
	h.m.SetSession(9, &h.out)
	h.serve()
	if len(h.m.leftLocks) != 0 {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
}

// Two nodes append in turn under the lock, each kernel sending the size it held before the other's
// append: each record lands past the other's, the second node reading the size again after it
// takes the key and the first holding the size it has since read.
func TestAppendsUnderTheLockFromTwoNodesLandInTurn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	appendAt := func(h *mount, fh, owner, kernelSize uint64, rec string) {
		h.t.Helper()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, owner, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: kernelSize, Size: uint32(len(rec)), Data: []byte(rec), Flags: openAppend}))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, owner, 0, wholeFile, fuseproto.LockUnlock, false)))
		h.settle()
	}
	appendAt(h, fh, 1, 0, "aaaa")
	appendAt(b, bfh, 2, 0, "bbbb")
	appendAt(h, fh, 1, 4, "cccc")
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := h.read(ino, fh, 0, 64); string(got) != "aaaabbbbcccc" {
		t.Fatalf("the log reads %q, want each append past the last", got)
	}
}

// An unlock commits the file's writes before it lets go of the key, though the commit first reads
// the file's purge entry, as it does once a fetch since the write found the attributes moved:
//  1. b appends "aaaa" under the lock and lets go; h takes the lock and appends "bbbb".
//  2. Another node touches the file, and a GETATTR of h's shows it.
//  3. h lets go; the purge entry its commit reads is answered after every Txn h sends.
//  4. b takes the lock and appends "cccc"; the log reads "aaaabbbbcccc".
func TestAnUnlockWaitingOnThePurgeEntryCommitsFirst(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	appendRec := func(h *mount, fh, owner uint64, rec string) {
		h.t.Helper()
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, owner, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: uint32(len(rec)), Data: []byte(rec), Flags: openAppend}))
	}
	appendRec(b, bfh, 2, "aaaa")
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	appendRec(h, fh, 1, "bbbb")
	h.changedElsewhere(ino)
	h.held = true
	u := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	for len(h.sent) > 0 {
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
		h.serve()
	}
	// b's process appends as soon as its lock is granted, before or after h's unlock returns.
	b.held = true
	l := b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false))
	b.settle()
	b.held = false
	bAppends := func() {
		b.ok(l)
		b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("cccc"), Flags: openAppend}))
	}
	granted := b.replied(l)
	if granted {
		bAppends()
	}
	h.held = false
	h.settle()
	h.ok(u)
	if !granted {
		b.pollOnce()
		b.held = false
		bAppends()
	}
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	b.settle()
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := h.read(ino, fh, 0, 64); string(got) != "aaaabbbbcccc" {
		t.Fatalf("the log reads %q: the next holder's append landed over the last holder's, let go of before its commit", got)
	}
}

// A lock key the session took through a Lock Txn whose answer was lost drops the kernel's
// attributes of the file, as one whose answer came does:
//  1. b appends "aaaa" under the lock and lets go.
//  2. h asks the lock; its Lock Txn applies, but the answer is lost, and its resend fails its check
//     on the key the first copy put, so h reads the keys again and finds its own.
//  3. h appends "bbbb"; the log reads "aaaabbbb".
func TestAKeyTakenByALockWhoseAnswerWasLostDropsTheAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "log")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: bfh, Size: 4, Data: []byte("aaaa"), Flags: openAppend}))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))

	h.held = true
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
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 4, Data: []byte("bbbb"), Flags: openAppend}))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	h.settle()
	b.ok(b.send(lk(fuseproto.OpSetlkw, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
	if got := b.read(ino, bfh, 0, 64); string(got) != "aaaabbbb" {
		t.Fatalf("the log reads %q: an append under a key found by a rescan landed over the last holder's record", got)
	}
}
