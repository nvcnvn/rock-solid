package fsclient

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Session 9 asks for the file's exclusive lock while nobody holds it: it read the keys, and its Txn is held up on the way to the
// shard's leader, as by a cut link that heals. Meanwhile session 7 takes the lock, writes, and is fenced at version 2; session 8 frees
// its key, which raises the lock's floor to 2, and unlocks. Session 9's Txn then lands. Its node's table still acknowledges version 1,
// so only the floor key tells it of 7's fence. Its Txn fails its check, it reads the keys again, and holds the lock with floor 2: with floor 1 a storage node
// that has not heard of the fence takes 9's write, acknowledges it, and then lets 7's late write land over it
// (chunkstore's TestAWriteBelowItsLocksFloorIsOverwrittenByTheFencedHolders).
func TestALockGrantedByALateTxnNamesTheFloorRaisedMeanwhile(t *testing.T) {
	for _, mode := range []uint32{fuseproto.LockWrite, fuseproto.LockRead} {
		a := newMount(t, Config{})
		ino, fh := a.create(meta.RootInode, "f")
		c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
		cfh := c.open(ino).Fh

		c.held = true
		u := c.send(lk(fuseproto.OpSetlk, ino, cfh, 5, 0, wholeFile, mode, false))
		for len(c.sent) == 0 {
			rd := c.reads[0]
			c.reads = c.reads[1:]
			c.answerRead(rd)
			c.serve()
		}

		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
		bfh := b.open(ino).Fh
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
		b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))

		c.held = false
		c.serve()
		c.settle()
		errno, _ := c.reply(u)
		if errno != 0 {
			t.Errorf("mode %d: session 9's lock request, late over a lock that is free again, answered %v", mode, errno)
		} else if heldFloor(c) < 2 {
			t.Errorf("mode %d: session 9 holds the lock with floor %d, below version 2 that freed session 7's key; keys %+v", mode, heldFloor(c), lockKeys(c, ino))
		}
	}
}

// A lock request whose scan stops before the floor key, which is the last, is refused, not granted
// with a floor it did not read nor tried for ever: here as many sessions as a scan reads share the lock.
func TestALockWhoseScanMissesTheFloorKeyIsRefused(t *testing.T) {
	a := newMount(t, Config{})
	ino, _ := a.create(meta.RootInode, "f")
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	cfh := c.open(ino).Fh
	put := func(mode byte, session uint64, value []byte) {
		k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeLock, Mode: mode, Session: session})
		if err == nil {
			err = a.s.Apply(&meta.Txn{Ops: []meta.Op{meta.Put(k, value)}}, &meta.Result{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	put(meta.LockFloorMode, 0, binary.BigEndian.AppendUint64(nil, 2))
	for s := range uint64(lockScan) {
		put(meta.LockShared, 100+s, nil)
	}
	errno, _ := c.reply(c.send(lk(fuseproto.OpSetlk, ino, cfh, 5, 0, wholeFile, fuseproto.LockRead, false)))
	if errno != int32(ENOLCK) {
		t.Fatalf("a shared lock beside %d others answered %v with floor %d, want ENOLCK", lockScan, errno, heldFloor(c))
	}
}
