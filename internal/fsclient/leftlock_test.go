package fsclient

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A process holding a lock of a session the mount has left still relies on it, though the
// fence freed its key for another node: until it lets go, the mount changes nothing, as the
// process may write through a file it opened under the next session (issue #73, an appender's
// line landed over another node's acknowledged one).
func TestAMountChangesNothingWhileALockOfItsLeftSessionIsHeld(t *testing.T) {
	for _, flock := range []bool{true, false} {
		h := newMount(t, Config{})
		lock, lfh := h.create(meta.RootInode, "lock")
		data, dfh := h.create(meta.RootInode, "data")
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
		h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		h.m.SetSession(8, &h.out)
		h.serve()
		fh := h.open(data).Fh
		h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
		if why := h.m.Refusing(); !strings.HasPrefix(why, "pid 1 may rely on a lock of inode ") {
			t.Fatalf("refusing %q", why)
		}
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d"), Mode: 0o755}), EIO)
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: lock, Fh: lfh, LockOwner: 2}), EIO)
		h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
		if flock {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: lock, Fh: lfh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
		} else {
			h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: lock, Fh: lfh, LockOwner: 1})
		}
		h.ok(h.write(data, fh, 0, []byte("10 42103\n")))
		if why := h.m.Refusing(); why != "" {
			t.Fatalf("refusing %q once let go", why)
		}
	}
}

// An OPEN with O_TRUNC truncates the file it opens, so a mount whose process relies on a lock of a
// session it left refuses it too.
func TestAMountTruncatesNothingWhileALockOfItsLeftSessionIsHeld(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.write(data, dfh, 0, []byte("11 48714\n")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: data, Fh: dfh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.m.SetSession(8, &h.out)
	h.serve()
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: data, Flags: 1 | oTrunc}), EIO)
	if got := h.read(data, h.open(data).Fh, 0, 64); string(got) != "11 48714\n" {
		t.Fatalf("read %q", got)
	}
}

// A process unlocking part of its lock still relies on the rest: a fence while that unlock is in
// flight keeps the lock as left.
func TestAPartialUnlockInFlightAtAFenceLeavesTheRestLeft(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, 9, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 10, wholeFile, fuseproto.LockRead, false)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, 9, fuseproto.LockUnlock, false))
	h.held = false
	if len(h.reads)+len(h.sent) == 0 {
		t.Fatal("the unlock is not in flight")
	}
	h.reads, h.sent = nil, nil
	h.m.SetSession(8, &h.out)
	h.serve()
	fh := h.open(data).Fh
	h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
}

// A process that locked bytes of a file lets go of a left lock by unlocking those bytes, as it
// would its lock: a mount kept refusing changes until it closed the file would stay refusing
// under a process that keeps its files open.
func TestALeftLockIsLetGoOfByUnlockingItsBytes(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 10, 19, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 30, 39, fuseproto.LockRead, false)))
	h.m.SetSession(8, &h.out)
	h.serve()
	fh := h.open(data).Fh
	for _, b := range [][2]uint64{{10, 14}, {30, 39}, {0, 9}} {
		h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, b[0], b[1], fuseproto.LockUnlock, false))
		h.errno(h.write(data, fh, 0, []byte("x")), EIO)
	}
	h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 15, 19, fuseproto.LockUnlock, false))
	h.ok(h.write(data, fh, 0, []byte("x")))
}
