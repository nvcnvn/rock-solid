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

// GETLK from other open files names an open file's OFD lock only over its bytes, never to the open
// file itself, and not once its last close is read, though the release's Txn is still in flight:
// xfstests' generic/478 asks right after the close (#211).
func TestAGetlkNamesAnOFDLockOnlyWhereItConflicts(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	ofd := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, ofd, 9, 0, 9, fuseproto.LockWrite, false)))
	want := func(when string, owner, start, end uint64, typ uint32) {
		t.Helper()
		g := h.send(lk(fuseproto.OpGetlk, ino, fh, owner, start, end, fuseproto.LockWrite, false))
		h.held = false
		h.settle()
		h.serve()
		if _, body := h.reply(g); le.Uint32(body[16:]) != typ {
			t.Errorf("%s: GETLK of [%d, %d] by owner %d answered type %d, want %d", when, start, end, owner, le.Uint32(body[16:]), typ)
		}
	}
	want("held", 8, 5, 24, fuseproto.LockWrite)
	want("held", 8, 20, 29, fuseproto.LockUnlock)
	want("held", 9, 0, 9, fuseproto.LockUnlock)
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: ofd})
	if len(h.sent) == 0 {
		t.Fatal("no release Txn in flight")
	}
	want("closing", 8, 0, 9, fuseproto.LockUnlock)
	want("closed", 8, 0, 9, fuseproto.LockUnlock)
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

// Two shared flocks of one mount, each an open file's, converting to exclusive both get through in
// turn, as on Linux, where a conversion drops the old lock before it waits: keeping it would make
// the second converter close a cycle.
func TestTwoSharedFlocksOfOneMountConvertingGetThroughInTurn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fhs := []uint64{fh, h.open(ino).Fh}
	for i, fh := range fhs {
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, uint64(i+1), 0, wholeFile, fuseproto.LockRead, true)))
	}
	var waits []uint64
	for i, fh := range fhs {
		waits = append(waits, h.send(lk(fuseproto.OpSetlkw, ino, fh, uint64(i+1), 0, wholeFile, fuseproto.LockWrite, true)))
	}
	first := slices.IndexFunc(waits, h.replied)
	if first < 0 || h.replied(waits[1-first]) {
		t.Fatalf("two shared flocks converting: answered %v and %v, want one", h.replied(waits[0]), h.replied(waits[1]))
	}
	h.ok(waits[first])
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fhs[first], uint64(first+1), 0, wholeFile, fuseproto.LockUnlock, true)))
	h.ok(waits[1-first])
}

// The same on two nodes, where each node's shared key refused the other's conversion until a
// signal: a conversion that must wait weakens the key its dropped flock held.
func TestTwoSharedFlocksOfTwoNodesConvertingGetThroughInTurn(t *testing.T) {
	a := newMount(t, Config{})
	ino, afh := a.create(meta.RootInode, "f")
	b := otherNode(a)
	ms, fhs := []*mount{a, b}, []uint64{afh, b.open(ino).Fh}
	var waits []uint64
	for i, m := range ms {
		m.ok(m.send(lk(fuseproto.OpSetlk, ino, fhs[i], uint64(i+1), 0, wholeFile, fuseproto.LockRead, true)))
	}
	for i, m := range ms {
		m.held = true
		waits = append(waits, m.send(lk(fuseproto.OpSetlkw, ino, fhs[i], uint64(i+1), 0, wholeFile, fuseproto.LockWrite, true)))
		m.settle()
	}
	for range 3 {
		a.pollOnce()
		b.pollOnce()
	}
	first := slices.IndexFunc([]bool{a.replied(waits[0]), b.replied(waits[1])}, func(r bool) bool { return r })
	if first < 0 || ms[1-first].replied(waits[1-first]) {
		t.Fatalf("two nodes' shared flocks converting: answered %v and %v, want one", a.replied(waits[0]), b.replied(waits[1]))
	}
	w, l := ms[first], ms[1-first]
	w.ok(waits[first])
	w.held = false
	w.ok(w.send(lk(fuseproto.OpSetlk, ino, fhs[first], uint64(first+1), 0, wholeFile, fuseproto.LockUnlock, true)))
	for range 3 {
		l.pollOnce()
	}
	l.ok(waits[1-first])
}

func (h *mount) replied(u uint64) bool {
	return slices.ContainsFunc(h.replies, func(b []byte) bool { return le.Uint64(b[8:]) == u })
}

// A downgrade from an exclusive flock commits the writes made under it before the key weakens,
// also when the daemon dies while the commit is in flight: the successor serving the kernel's
// resent downgrade commits them, so the file's mtime changes and another node's kernel, taking the
// lock, drops its pages of the file.
func TestAFlockDowngradeCutShortByARestartCommitsItsWrites(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	before := h.attr(ino).Mtime
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.write(ino, fh, 0, []byte("world")))
	h.held = true
	down := lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)
	down.Unique = h.send(down)
	h.held = false
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.ok(h.resend(down))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, true)))
	if h.attr(ino).Mtime == before {
		t.Fatal("another node shares the flock before the writes made under it are committed")
	}
}

// A flock conversion that dropped its owner's shared lock and is interrupted while it waits behind
// the successor's settling of the key, which counted the dropped lock, leaves no key: another
// node then takes the file exclusive.
func TestAnInterruptedConversionBehindTheSettlingLeavesNoKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	h.held = true
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	up := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: up})
	h.errno(up, EINTR)
	h.held = false
	h.settle()
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, true)))
}

// A downgrade of an exclusive flock is never refused, as on Linux, which swaps the lock under the
// file's lock list's spinlock: another open file's exclusive flock asked meanwhile, while the
// downgrade commits the writes made under it, is refused instead.
func TestAFlockDowngradeCommittingItsWritesIsNotOvertaken(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.held = true
	down := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true))
	other := h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, true))
	h.held = false
	h.settle()
	h.ok(down)
	h.errno(other, EAGAIN)
}

// A flock upgrade refused under LOCK_NB leaves its open file no lock, as on Linux: once the other
// shared holder lets go, a third open file takes the file exclusive.
func TestARefusedFlockUpgradeLeavesNoLock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fhs := []uint64{fh, h.open(ino).Fh, h.open(ino).Fh}
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fhs[0], 1, 0, wholeFile, fuseproto.LockRead, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fhs[1], 2, 0, wholeFile, fuseproto.LockRead, true)))
	h.errno(h.send(lk(fuseproto.OpSetlk, ino, fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, true)), EAGAIN)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fhs[1], 2, 0, wholeFile, fuseproto.LockUnlock, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fhs[2], 3, 0, wholeFile, fuseproto.LockWrite, true)))
}

// A flock downgrade interrupted while it waits behind the successor's settling of the key still
// downgrades, as Linux never blocks one: its process relies on no more than the shared lock it
// asked for, so another node shares the file.
func TestAnInterruptedFlockDowngradeStillShares(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.held = true
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	down := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: down})
	h.held = false
	h.settle()
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockRead, true))); errno != 0 {
		t.Fatalf("another node's shared flock answered %d after the process asked to share the file", errno)
	}
}

// A flock downgrade interrupted behind the successor's settling, whose open file a forked process
// sharing it unlocks first, asks for a lock its owner no longer holds: once another node takes
// the file exclusive, it must answer the interrupt, as Linux answers a blocked flock's signal,
// rather than wait for the other node to let go.
func TestADowngradeThatAnUnlockAheadMadeAnAcquireStillAnswersItsInterrupt(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.held = true
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	unlock := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, true))
	down := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: down})
	for !h.replied(unlock) {
		if i := slices.IndexFunc(h.reads, func(rd Read) bool { return !rd.Poll }); i >= 0 {
			rd := h.reads[i]
			h.reads = slices.Delete(h.reads, i, i+1)
			h.answerRead(rd)
		} else if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		} else {
			t.Fatal("the unlock waits on nothing held")
		}
		h.serve()
	}
	h.ok(unlock)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, true)))
	h.settle()
	for range 5 {
		h.pollOnce()
	}
	if !h.replied(down) {
		t.Fatal("an interrupted SETLKW waits for another node's exclusive flock with no end")
	}
	h.errno(down, EINTR)
}

// A flock unlock (LOCK_UN, sent as a SETLKW) interrupted while it waits behind the successor's
// settling still lets go, as Linux never blocks one: another node then takes the file exclusive.
func TestAnInterruptedFlockUnlockStillLetsGo(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.held = true
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	un := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, true))
	h.send(fuseproto.Request{Opcode: fuseproto.OpInterrupt, Interrupted: un})
	h.held = false
	h.settle()
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, bfh, 2, 0, wholeFile, fuseproto.LockWrite, true))); errno != 0 {
		t.Fatalf("another node's exclusive flock answered %d after the process let go of the file", errno)
	}
}
