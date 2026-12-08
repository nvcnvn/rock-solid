package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// As on a local file system, a flock and an fcntl lock of one file never conflict: one process
// holds both, each kind under a key of its own, while each still excludes its own kind.
func TestFlockAndFcntlLocksOfOneFileAreApart(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "mbox")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, h.open(ino).Fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, true)))
	if ks := lockKeys(h, ino); len(ks) != 2 || ks[0].Mode != meta.LockExclusive || ks[1].Mode != meta.LockFlock|meta.LockExclusive {
		t.Fatalf("an fcntl lock and a flock left keys %+v", ks)
	}
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockRead, true)), EAGAIN)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockRead, false)), EAGAIN)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: 2, OpFlags: fuseproto.ReleaseFlockUnlock}))
	if ks := lockKeys(h, ino); len(ks) != 1 || ks[0].Mode != meta.LockExclusive {
		t.Fatalf("the flock's close left keys %+v", ks)
	}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, wholeFile, fuseproto.LockRead, true)))
}

// A flock on one node and an fcntl lock on another, both exclusive, hold together, and each node
// is refused the kind the other holds.
func TestFlockAndFcntlLocksFromTwoNodesAreApart(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	b.errno(b.send(lk(fuseproto.OpSetlk, ino, bfh, 4, 0, wholeFile, fuseproto.LockRead, true)), EAGAIN)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false)), EAGAIN)
	if ks := lockKeys(h, ino); len(ks) != 2 || ks[0].Session != 8 || ks[1].Session != 7 {
		t.Fatalf("the two nodes' locks left keys %+v", ks)
	}
}

// SETLKWs waiting on each other's ranges in a cycle answer EDEADLK for the one closing it, as on
// Linux, and a chain of waits through ranges that miss the owner's is no cycle: owner 1 waits for
// owner 2, which waits for owner 3's range, not owner 1's.
func TestBlockingLocksInACycleAnswerEDEADLK(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 10, 19, fuseproto.LockRead, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 20, 29, fuseproto.LockWrite, false)))
	second := h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 20, 29, fuseproto.LockWrite, false))
	first := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 10, 19, fuseproto.LockWrite, false))
	h.errno(h.send(lk(fuseproto.OpSetlkw, ino, fh, 3, 0, 9, fuseproto.LockWrite, false)), EDEADLK)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 20, 29, fuseproto.LockUnlock, false)))
	h.ok(second)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 10, 19, fuseproto.LockUnlock, false)))
	h.ok(first)
}

// An OFD lock's owner is its open file, which no FLUSH names: the open file's RELEASE frees it,
// before and after a restart, as Linux frees OFD locks at the description's last close, while a
// process's fcntl lock taken through another open file of the file stays.
func TestAnOFDLockIsFreedAtItsOpenFilesRelease(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "disk.img")
	for _, restart := range []bool{false, true} {
		ofd := h.open(ino).Fh
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockRead, false)))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, ofd, 9, 0, 9, fuseproto.LockRead, false)))
		if restart {
			h.successor(h.m.Handles(nil), h.m.Locks(nil))
		}
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: ofd}))
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockWrite, false)))
		h.errno(h.send(lk(fuseproto.OpSetlk, ino, fh, 3, 0, 9, fuseproto.LockRead, false)), EAGAIN)
	}
}

// A process's close names it in a FLUSH whose own unlock may still wait on its key when the
// process locks again through another open file, and the closed file's RELEASE may come after
// that: the RELEASE must not free the new lock, which the process holds through an open fd.
func TestAReleaseLeavesALockTakenThroughAnotherOpenFileAfterTheFlush(t *testing.T) {
	h := newMount(t, Config{})
	ino, a := h.create(meta.RootInode, "f")
	b := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, a, 1, 0, 9, fuseproto.LockWrite, false)))
	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: a, LockOwner: 1})
	relock := h.send(lk(fuseproto.OpSetlk, ino, b, 1, 0, 9, fuseproto.LockWrite, false))
	release := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: a})
	h.settle()
	h.held = false
	h.ok(flush)
	h.ok(relock)
	h.ok(release)
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, b, 2, 0, 9, fuseproto.LockWrite, false)), EAGAIN)
}

// A cycle of SETLKWs through two files answers EDEADLK for the one closing it, as Linux finds
// cycles across files (posix_locks_deadlock walks every blocked lock, not one file's).
func TestACycleOfWaitsAcrossTwoFilesAnswersEDEADLK(t *testing.T) {
	h := newMount(t, Config{})
	f1, fh1 := h.create(meta.RootInode, "f1")
	f2, fh2 := h.create(meta.RootInode, "f2")
	h.ok(h.send(lk(fuseproto.OpSetlk, f1, fh1, 1, 0, 0, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, f2, fh2, 2, 0, 0, fuseproto.LockWrite, false)))
	first := h.send(lk(fuseproto.OpSetlkw, f2, fh2, 1, 0, 0, fuseproto.LockWrite, false))
	h.errno(h.send(lk(fuseproto.OpSetlkw, f1, fh1, 2, 0, 0, fuseproto.LockWrite, false)), EDEADLK)
	h.ok(h.send(lk(fuseproto.OpSetlk, f2, fh2, 2, 0, 0, fuseproto.LockUnlock, false)))
	h.ok(first)
}

// A close frees a process's fcntl locks of the file before close returns, as on Linux: its FLUSH
// is answered while the unlock's Txn is still out, so a SETLKW the process sends next must not
// count the range it let go. Owner 2, holding f1, waits for f2; owner 1 closes f2 and waits for
// f1: no cycle.
func TestAWaitAfterACloseCountsNoLockTheCloseFreed(t *testing.T) {
	h := newMount(t, Config{})
	f1, fh1 := h.create(meta.RootInode, "f1")
	f2, fh2 := h.create(meta.RootInode, "f2")
	h.ok(h.send(lk(fuseproto.OpSetlk, f2, fh2, 1, 0, 0, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, f1, fh1, 2, 0, 0, fuseproto.LockWrite, false)))
	second := h.send(lk(fuseproto.OpSetlkw, f2, fh2, 2, 0, 0, fuseproto.LockWrite, false))
	h.held = true
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f2, Fh: fh2, LockOwner: 1, PID: 1}))
	first := h.send(lk(fuseproto.OpSetlkw, f1, fh1, 1, 0, 0, fuseproto.LockWrite, false))
	if slices.ContainsFunc(h.replies, func(b []byte) bool { return le.Uint64(b[8:]) == first }) {
		h.errno(first, 0)
	}
	h.held = false
	h.settle()
	h.ok(second)
	h.ok(h.send(lk(fuseproto.OpSetlk, f1, fh1, 2, 0, 0, fuseproto.LockUnlock, false)))
	h.ok(first)
}

// The same through an explicit unlock from another thread of the owner: the unlock's Txn is out,
// and the owner's range it frees closes no cycle.
func TestAWaitBesideAnUnlockInFlightCountsNoLockItFrees(t *testing.T) {
	h := newMount(t, Config{})
	f1, fh1 := h.create(meta.RootInode, "f1")
	f2, fh2 := h.create(meta.RootInode, "f2")
	h.ok(h.send(lk(fuseproto.OpSetlk, f2, fh2, 1, 0, 0, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, f1, fh1, 2, 0, 0, fuseproto.LockWrite, false)))
	h.held = true
	unlock := h.send(lk(fuseproto.OpSetlk, f2, fh2, 1, 0, 0, fuseproto.LockUnlock, false))
	second := h.send(lk(fuseproto.OpSetlkw, f2, fh2, 2, 0, 0, fuseproto.LockWrite, false))
	first := h.send(lk(fuseproto.OpSetlkw, f1, fh1, 1, 0, 0, fuseproto.LockWrite, false))
	if slices.ContainsFunc(h.replies, func(b []byte) bool { return le.Uint64(b[8:]) == first }) {
		h.errno(first, 0)
	}
	h.held = false
	h.settle()
	h.ok(unlock)
	h.ok(second)
	h.ok(h.send(lk(fuseproto.OpSetlk, f1, fh1, 2, 0, 0, fuseproto.LockUnlock, false)))
	h.ok(first)
}
