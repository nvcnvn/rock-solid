package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A lock request that waits behind another through a handle of session 7 runs on once the mount
// takes session 8: its grant takes session 8's key, which the process's close through its handle
// of the left session, refused, never frees.
func TestALockWaitingAcrossASessionChangeLeavesNoKeyAtItsClose(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	second := h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	h.m.SetSession(8, &h.out)
	h.serve()
	h.settle()
	h.held = false
	errno, _ := h.reply(second)
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 2})
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the waiting lock answered %d under the new session, and its close left keys %+v", errno, ks)
	}
}

// A flock downgrade weakens its owner's lock though the session lost its key, as an unlock lets
// go: refused, the mount would keep the exclusive lock the process gave up, as left once it learns
// of the fence, with no process relying on it.
func TestAFlockDowngradeWeakensThoughTheSessionLostItsKey(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, true)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, true)))
	h.m.SetSession(9, &h.out)
	h.serve()
	if len(h.m.leftLocks) != 1 || h.m.leftLocks[0].Mode != meta.LockFlock|meta.LockShared {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
}

// A SETLKW through a handle of session 7, held out by another owner of the mount when the mount
// takes session 8, is answered EIO: the change frees the owner's lock, and waking nothing would leave
// the process waiting for a lock nobody holds until a signal.
func TestASetlkwHeldOutByAnOwnerAcrossASessionChangeIsAnswered(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	w := h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.m.SetSession(8, &h.out)
	h.serve()
	h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, LockOwner: 1})
	if len(h.m.leftLocks) != 0 {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
	h.errno(w, EIO)
}

// A downgrade over two adjacent ranges its owner holds weakens them though the session lost its
// key, as one over a single range does: Linux never refuses a downgrade.
func TestADowngradeOverAdjacentRangesWithoutTheKeyWeakens(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 10, 19, fuseproto.LockWrite, false)))
	b := otherNode(h)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 9, Live: []uint64{8}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 19, fuseproto.LockRead, false)))
}

// An unlock that fails before the session changes lets go of nothing, as its process is told: the
// mount refuses every write, another process's on another file too, until that process's close, and
// serves them from then on. Planted, leftSticks refuses them for good.
func TestALockWhoseUnlockFailedIsLeftUntilItsClose(t *testing.T) {
	for _, sticks := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.leftSticks = sticks
		ino, fh := h.create(meta.RootInode, "f")
		other, _ := h.create(meta.RootInode, "g")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.held = true
		unlock := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		for _, s := range h.sent {
			h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrMalformed, &h.out)
		}
		h.sent = nil
		h.serve()
		h.errno(unlock, EIO)
		h.held = false
		h.m.SetSession(8, &h.out)
		h.serve()
		wfh := h.open(other).Fh
		h.errno(h.write(other, wfh, 0, []byte("x")), EIO)
		if h.m.Refusing() == "" {
			t.Fatal("the mount refuses a write and does not say so")
		}
		h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
		if errno, _ := h.reply(h.write(other, wfh, 0, []byte("x"))); (errno != 0) != sticks {
			t.Fatalf("planted %v, a write after the close answers %d", sticks, errno)
		}
	}
}

// A close whose unlock fails, its Txn answered with an error, lets go of the owner's lock all the
// same, as Linux frees a process's locks at its close, and settles the session's key: kept, the
// lock would be left at the next session, failing every change of the mount, with no close left
// to let go of it.
func TestACloseWhoseUnlockFailsLetsGoOfTheLock(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	other, _ := h.create(meta.RootInode, "g")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	for _, s := range h.sent {
		h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrMalformed, &h.out)
	}
	h.sent = nil
	h.serve()
	h.settle()
	h.held = false
	h.ok(flush)
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("the failed unlock left keys %+v", ks)
	}
	h.m.SetSession(8, &h.out)
	h.serve()
	if len(h.m.leftLocks) != 0 {
		t.Fatalf("left locks %+v", h.m.leftLocks)
	}
	h.ok(h.write(other, h.open(other).Fh, 0, []byte("x")))
}

// A release under way as the mount takes a new session ends with the old one: of a lock that waited behind it, the trace
// names the unlock its own release starts with, by which the recall model's check takes the freed key.
func TestATraceNamesTheUnlockOfAReleaseAfterASessionChange(t *testing.T) {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns sent for the unlock", len(h.sent))
	}
	h.m.SetSession(8, &h.out)
	h.serve()
	h.held = false
	fh = h.open(ino).Fh
	next := h.send(lk(fuseproto.OpSetlkw, ino, fh, 2, 0, wholeFile, fuseproto.LockWrite, false))
	h.settle()
	h.ok(next)
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockUnlock, false)))
	var steps []trace.FileStep
	for _, r := range f.recs {
		if step := trace.FileStep(r.Fields[2]); r.Fields[1] == 8 && step != trace.FileOpening && step != trace.FileOpened {
			steps = append(steps, step)
		}
	}
	if want := []trace.FileStep{trace.FileLocked, trace.FileUnlock, trace.FileFree, trace.FileUnlocked}; !slices.Equal(steps, want) {
		t.Errorf("the next session's lock and unlock left steps %v, want %v", steps, want)
	}
}
