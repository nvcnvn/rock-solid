package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A shared (read) lock holder after the next names the floor that freed the fenced key.
func TestASharedLockHolderAfterTheNextNamesTheLockFloor(t *testing.T) {
	for _, flock := range []bool{false, true} {
		a := newMount(t, Config{})
		ino, fh := a.create(meta.RootInode, "f")
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
		bfh := b.open(ino).Fh
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, flock)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, flock)))
		c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
		c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockRead, flock)))
		if f := heldFloor(c); f < 2 {
			t.Fatalf("flock=%v: shared holder after next names floor %d < 2", flock, f)
		}
	}
}

// Two frees in a row: 7 fenced at 2, 8 frees it (floor 2) and is fenced at 3, 9 frees 8's key
// with a shared lock (floor 3, over an existing floor key) and unlocks; 10, its node at 1, names 3.
func TestALockHolderAfterTwoFreesNamesTheNewerFloor(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 11, Live: []uint64{8, 9, 10}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 3, Acked: 3, Next: 11, Live: []uint64{9, 10}})
	cfh := c.open(ino).Fh
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, cfh, 4, 0, wholeFile, fuseproto.LockRead, false)))
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, cfh, 4, 0, wholeFile, fuseproto.LockUnlock, false)))
	d := sessionNode(a, 10, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 11, Live: []uint64{7, 8, 9, 10}})
	d.ok(d.send(lk(fuseproto.OpSetlk, ino, d.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(d); f < 3 {
		t.Fatalf("holder after two frees names floor %d < 3; keys %+v", f, lockKeys(d, ino))
	}
}

// The floor key never blocks: a shared and then an exclusive lock of live sessions over it.
func TestTheLockFloorKeyNeverConflicts(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 11, Live: []uint64{8, 9}})
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 11, Live: []uint64{8, 9}})
	cfh := c.open(ino).Fh
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, cfh, 4, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, cfh, 4, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(c); f < 2 {
		t.Fatalf("floor %d", f)
	}
}
