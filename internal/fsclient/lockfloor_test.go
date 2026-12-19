package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// sessionNode is another node of a's store whose mount serves session, its node holding table t.
func sessionNode(a *mount, session uint64, t chunkstore.SessionTable) *mount {
	c := otherNode(a)
	c.m = New(Config{Volume: vol, Session: session, Mount: 1, SlotLimit: 1 << 20})
	c.m.left = meta.SessionLease
	c.m.node(meta.RootInode).attr = rootAttr
	c.m.SetSessions(&t)
	return c
}

// heldFloor is the floor c's chunk writes and reads name.
func heldFloor(c *mount) uint64 { return max(c.m.floor, c.m.sessions.Acked) }

// holderAfterNext runs #253's lock sequence and returns the floor session 9 holds the lock with.
// Session 7 holds the lock and is fenced at version 2; session 8, its node's table acknowledging
// version 2, frees 7's key with a shared lock and unlocks; session 9, planted p, its node's table
// acknowledging only version 1, takes the lock exclusively.
func holderAfterNext(t *testing.T, p plants) (uint64, []meta.Key) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))

	b := otherNode(a)
	b.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))

	c := otherNode(a)
	c.m = New(Config{Volume: vol, Session: 9, Mount: 1, SlotLimit: 1 << 20})
	c.m.left, c.m.plant = meta.SessionLease, p
	c.m.node(meta.RootInode).attr = rootAttr
	c.m.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	return max(c.m.floor, c.m.sessions.Acked), lockKeys(c, ino)
}

// A lock's holder after the next one names as its floor at least the acknowledged version that
// freed the fenced holder's key, though its node's table is older (#253). With floor 1, a primary
// cut off from the control plane and counted acknowledged through its down mark would order 9's
// write, then 7's late write after it.
func TestALockHolderAfterTheNextNamesTheFloorThatFreedTheFencedKey(t *testing.T) {
	if f, ks := holderAfterNext(t, plants{}); f < 2 {
		t.Fatalf("session 9 holds the lock with floor %d, below version 2 that freed session 7's key; keys %+v", f, ks)
	}
}

// The sessions model's neg-unlock-floor-lost: a holder after the next that takes no lock floor
// names its node's older acknowledged version.
func TestPlantedLockFloorLostNamesTooOldAFloor(t *testing.T) {
	if f, _ := holderAfterNext(t, plants{lockFloorLost: true}); f != 1 {
		t.Fatalf("with the lock floor lost, session 9 holds the lock with floor %d, not its node's 1", f)
	}
}

// A lock request of an older release scans modes LockShared to LockExclusive alone, and would
// read a floor key there as a dead session's shared lock, to delete or to wait on: the floor key
// lies past that range.
func TestTheLockFloorKeyLiesPastTheRangeAnOlderReleaseScans(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(b); f < 2 {
		t.Fatalf("floor %d: no floor key written", f)
	}
	var r meta.ScanResult
	from := append(b.m.bound(nil, ino, meta.InodeLock), meta.LockShared)
	to := append(b.m.bound(nil, ino, meta.InodeLock), meta.LockExclusive+1)
	if err := b.s.Scan(from, to, 100, &r); err != nil {
		t.Fatal(err)
	}
	for _, kv := range r.KVs {
		var k meta.Key
		if err := meta.DecodeKey(kv.Key, &k); err != nil || k.Session != 8 {
			t.Fatalf("an older release's scan reads key %+v (err %v), not session 8's alone", k, err)
		}
	}
}
