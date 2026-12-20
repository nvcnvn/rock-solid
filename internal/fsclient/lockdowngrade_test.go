package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// downgradedReaderFloor has a restarted daemon's successor, planted p, lower its adopted exclusive
// key to shared, by an owner's own downgrade or, with beside, by an unlock beside another owner's
// shared range, while its node's table does not list its incarnation yet; then another session,
// its node's table older, takes a shared lock, and the floor it reads with is returned.
func downgradedReaderFloor(t *testing.T, p plants, beside bool) uint64 {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	if beside {
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 99, fuseproto.LockWrite, false)))
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 200, 299, fuseproto.LockRead, false)))
	} else {
		a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	}
	restartUnlisted(a)
	a.m.plant = p
	var w uint64
	if beside {
		w = a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, 99, fuseproto.LockUnlock, false))
	} else {
		w = a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	}
	listInc(a)
	a.ok(w)
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d pending", n)
	}
	b := sessionNode(a, 8, incUnlisted)
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockRead, false)))
	return heldFloor(b)
}

// A successor's downgrade of its adopted exclusive lock, as SQLite makes at every commit, lets
// another session's reader in, which may read before the predecessor's late write lands: the
// reader names at least version 2, which lists the successor's incarnation, as after a
// successor's release (#277).
func TestAnOwnersDowngradeOfAnAdoptedLockRaisesTheFloor(t *testing.T) {
	if f := downgradedReaderFloor(t, plants{}, false); f < 2 {
		t.Fatalf("another session's reader after the successor's downgrade names floor %d, below version 2 that lists the successor's incarnation", f)
	}
}

// The same through a kernel unlock that leaves only another owner's shared range: the session's
// key drops from exclusive to shared.
func TestAnUnlockThatDowngradesAnAdoptedLockRaisesTheFloor(t *testing.T) {
	if f := downgradedReaderFloor(t, plants{}, true); f < 2 {
		t.Fatalf("another session's reader after the successor's unlock downgraded the key names floor %d, below version 2 that lists the successor's incarnation", f)
	}
}

// The sessions model's neg-downgrade-floor-lost: a successor's downgrade that raises no floor
// leaves the reader its node's older version.
func TestPlantedDowngradeFloorLostNamesTooOldAFloor(t *testing.T) {
	if f := downgradedReaderFloor(t, plants{downgradeFloorLost: true}, false); f != 1 {
		t.Fatalf("with the downgrade floor lost, the reader names floor %d, not its node's 1", f)
	}
}

// A successor that finds its predecessor's exclusive key only in its scan, the state it took
// listing no owner, and lowers it to shared before its incarnation is listed, relies on a key
// that still names the predecessor: the predecessor's late unlock deletes it, and another node
// takes the file exclusive. Answering the shared lock at once would leave two holders (lock run
// seed 5848 of range 2000, before this was scripted); it waits and is refused instead.
func TestADowngradeOfAForeignAdoptedKeyWaitsForItsRewrite(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.held = true
	a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	if len(a.sent) != 1 {
		t.Fatalf("the unlock sent %d Txns, want its Unlock", len(a.sent))
	}
	late := a.sent[0].Txn
	a.held = false
	hs := a.m.Handles(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&incUnlisted)
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks([]Lock{{Ino: ino}}, &a.out)
	a.serve()

	w := a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	a.apply(late)
	b := otherNode(a)
	x := b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))
	listInc(a)
	if ea, _ := a.reply(w); ea == 0 {
		if eb, _ := b.reply(x); eb == 0 {
			t.Fatalf("owner 2 holds the file shared while another node holds it exclusive")
		}
	}
}
