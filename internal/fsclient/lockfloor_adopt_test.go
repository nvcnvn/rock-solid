package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// successorFloor runs #253's lock sequence, then a successor daemon of the holder after the next,
// planted p, adopts its lock, its node's table still acknowledging only version 1, and returns the
// floor of its first chunk write under the adopted lock, sent before its settle scan returns.
func successorFloor(t *testing.T, p plants) uint64 {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}})
	bfh := b.open(ino).Fh
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	b.ok(b.send(lk(fuseproto.OpSetlk, ino, bfh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
	cfh := c.open(ino).Fh
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, cfh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(c); f < 2 {
		t.Fatalf("predecessor floor %d", f)
	}

	g, ctx, out := resumeMount(t, p, c.m.Handles(nil), c.m.Locks(nil), c.m.floor, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}, Incs: []uint64{1, 1, 2}})
	g.Settled()
	g.SetSession(ctx, 9, meta.SessionLease, out)
	out.Reset()
	g.chunk(ctx, &ChunkCall{File: g.m.file(ino), Data: words(1, 0, 64)})
	var u chunkstore.Update
	for _, act := range out.Actions {
		frame, data := chunkstore.Frame(ctx.Pool, &act.Msg)
		if k, err := chunkstore.Peek(frame); act.Kind == core.ActNetSend && err == nil && k == chunkstore.KindWrite && chunkstore.DecodeUpdate(frame, data, &u) == nil {
			return u.Floor
		}
	}
	t.Fatalf("no chunk write sent")
	return 0
}

// resumeMount is a mount resuming session 9 under incarnation 2, planted p, with a predecessor's
// handles, locks and floor, mapped on a placement table, its node holding session table tab.
func resumeMount(t *testing.T, p plants, hs []Handle, ls []Lock, floor uint64, tab chunkstore.SessionTable) (*Mount, *core.Context, *MountOutput) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.plant = p
	g.Resume(9, 2, fuseproto.Params{}, hs, ls, floor)
	out := &MountOutput{}
	g.SetSessions(&tab)
	g.SetSession(ctx, 9, meta.SessionLease, out)
	tbl := runTable()
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
	}
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	g.SetTable(ctx, &tbl, nil, out)
	return g, ctx, out
}

// A successor daemon names the lock floor its predecessor took the lock with, handed over with the
// lock, before its own scan reads it again.
func TestASuccessorOfALockHolderAfterTheNextKeepsTheLockFloor(t *testing.T) {
	if f := successorFloor(t, plants{}); f < 2 {
		t.Fatalf("the successor's write under the adopted lock names floor %d, below the lock's floor 2 its predecessor held it with", f)
	}
}

// The sessions model's neg-handoff-floor-lost: a successor that takes no floor from its
// predecessor names its node's older acknowledged version.
func TestPlantedFloorHandoffLostNamesTooOldAFloor(t *testing.T) {
	if f := successorFloor(t, plants{floorHandoffLost: true}); f != 1 {
		t.Fatalf("with the handed-over floor lost, the successor's write names floor %d, not its node's 1", f)
	}
}

// holderAfterRelease runs #277's order and returns the floor the next holder takes the lock with.
// Session 7 holds a lock; its daemon restarts, and the successor, planted p, adopts it, its node's
// table acknowledging version 2, which committed its incarnation, and gives the lock back; session
// 9, its node's table acknowledging only version 1, takes it.
func holderAfterRelease(t *testing.T, p plants) uint64 {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.successor(a.m.Handles(nil), a.m.Locks(nil))
	a.m.plant = p
	a.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 9}})
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Fatalf("the successor's unlock left keys %+v", ks)
	}
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}})
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	return heldFloor(c)
}

// The holder after a restarted daemon's successor gave the lock back names at least the version
// that committed the successor's incarnation (#277): with floor 1, a storage node marked down,
// counted as acknowledging version 2 without holding it, would order its write, then the
// predecessor's late write after it.
func TestTheHolderAfterASuccessorsReleaseNamesItsIncarnationsVersion(t *testing.T) {
	if f := holderAfterRelease(t, plants{}); f < 2 {
		t.Fatalf("the next holder names floor %d, below version 2 that committed the successor's incarnation", f)
	}
}

// The sessions model's neg-release-floor-lost: a successor's release that raises no floor leaves
// the next holder its node's older version.
func TestPlantedReleaseFloorLostNamesTooOldAFloor(t *testing.T) {
	if f := holderAfterRelease(t, plants{releaseFloorLost: true}); f != 1 {
		t.Fatalf("with the release floor lost, the next holder names floor %d, not its node's 1", f)
	}
}

// A close whose unlock fails, on a successor's adopted lock: the settle that follows
// still raises the floor to the successor's acknowledged version.
func TestAnAdoptedLocksCloseWhoseUnlockFailsStillRaisesTheFloor(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 9}})
	h.held = true
	flush := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1})
	n := 0
	for i := 0; i < 20 && len(h.reads)+len(h.sent) > 0; i++ {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			if n == 0 {
				h.m.TxnDone(&h.ctx, s.Token, nil, meta.ErrMalformed, &h.out)
				n++
				continue
			}
			h.answerTxn(s)
		}
		h.serve()
	}
	h.held = false
	h.serve()
	h.ok(flush)
	if n == 0 {
		t.Fatal("no Txn failed")
	}
	if ks := lockKeys(h, ino); len(ks) != 0 {
		t.Fatalf("keys left %+v", ks)
	}
	c := sessionNode(h, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}})
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	if f := heldFloor(c); f < 2 {
		t.Fatalf("next holder names floor %d, below 2", f)
	}
}

// settleFloor runs check 2's order on a successor, planted p, and returns the floor the next
// holder takes the lock with. The predecessor dies while its close releases its lock, so Locks
// lists the file with owner 0, and the successor's settle unlocks it. Its scan returns while it is
// unsettled, its node's table acknowledging version 1 and not yet listing incarnation 2, which
// version 2 commits; then the node holds that table, still acknowledging only version 1.
func settleFloor(t *testing.T, p plants) uint64 {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	hs := a.m.Handles(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left, a.m.plant = meta.SessionLease, p
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{1, 1}})
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks([]Lock{{Ino: ino}}, &a.out)
	a.serve()
	a.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 1, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{2, 1}})
	if a.m.incWait && a.m.incAt != 0 {
		a.m.incListed(&a.out)
	}
	a.serve()
	if ks := lockKeys(a, ino); len(ks) != 0 {
		t.Fatalf("keys left %+v", ks)
	}
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}})
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockWrite, false)))
	return heldFloor(c)
}

// A successor's settle that gives back its predecessor's lock, its scan returned before the
// node's table listed its incarnation, raises the floor to the version of the first table that
// does: the node's acknowledged version can lag the one that committed the incarnation.
func TestSettleUnlockBeforeSettledNamesIncarnationsVersion(t *testing.T) {
	if f := settleFloor(t, plants{}); f < 2 {
		t.Fatalf("next holder names floor %d, below 2", f)
	}
}

// The sessions model's neg-release-floor-early: a release raising the floor to the node's
// acknowledged version as its scan returns leaves the next holder that older version.
func TestPlantedReleaseFloorEarlyNamesTooOldAFloor(t *testing.T) {
	if f := settleFloor(t, plants{releaseFloorEarly: true}); f != 1 {
		t.Fatalf("with the release floor taken early, the next holder names floor %d, not 1", f)
	}
}

// A resumed mount's settle unlock of a predecessor's lock waits for a session table listing its
// incarnation, and the pass after the node holds one runs it.
func TestASettleUnlockWaitsForATableListingTheIncarnation(t *testing.T) {
	a := newMount(t, Config{})
	ino, _ := a.create(meta.RootInode, "f")
	g, ctx, out := resumeMount(t, plants{}, nil, []Lock{{Ino: ino}}, 0, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}, Incs: []uint64{1, 1, 1}})
	if !g.m.incWait {
		t.Fatal("the settle unlock went ahead before a table listed the incarnation")
	}
	g.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}, Incs: []uint64{1, 1, 2}})
	g.SetSession(ctx, 9, meta.SessionLease, out)
	if g.m.incWait || g.m.incAt != 2 {
		t.Fatalf("after a table listing the incarnation: waiting %v, incAt %d", g.m.incWait, g.m.incAt)
	}
}

// A successor's settle unlock of its predecessor's lock, parked for a table listing its
// incarnation, runs to its end once the mount leaves the resumed session for another, whose
// tables never list that incarnation: dropLocks clears fl.adopted and wakes it.
func TestAParkedSettleUnlockEndsWhenTheSessionChanges(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	hs := a.m.Handles(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{1, 1}})
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks([]Lock{{Ino: ino}}, &a.out)
	a.serve()
	if !a.m.incWait {
		t.Fatal("the settle unlock did not wait for a table listing the incarnation")
	}
	a.m.SetSession(8, &a.out)
	a.serve()
	a.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}, Incs: []uint64{1, 1}})
	a.serve()
	for _, fl := range a.m.locks {
		if len(fl.waiting) != 0 {
			t.Fatalf("file %d: %d lock ops still parked after the session changed", fl.ino, len(fl.waiting))
		}
	}
	if n := a.m.Pending(); n != 0 {
		t.Fatalf("%d ops pending after the session changed", n)
	}
}

// A process of a restarted daemon's node closes the file, which lets go of its adopted lock, and
// locks it again, before the node's table lists the successor's incarnation; the lock waits for the
// release, and once the table lists it, the lock it holds keeps its key, so another node's exclusive
// lock is refused.
func TestALockTakenAfterACloseOfAnAdoptedLockOutlivesTheClosesRelease(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	hs, ls := a.m.Handles(nil), a.m.Locks(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{1, 1}})
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks(ls, &a.out)
	a.serve()

	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	relock := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	a.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{2, 1}})
	if a.m.incWait && a.m.incAt != 0 {
		a.m.incListed(&a.out)
	}
	a.serve()
	a.ok(relock)

	b := sessionNode(a, 8, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 8}, Incs: []uint64{2, 1}})
	if errno, _ := b.reply(b.send(lk(fuseproto.OpSetlk, ino, b.open(ino).Fh, 3, 0, wholeFile, fuseproto.LockWrite, false))); errno == 0 {
		t.Fatalf("session 8 took an exclusive lock while owner 1 of session 7 holds the shared lock it took after its close; keys %+v", lockKeys(a, ino))
	}
}

// As above, with the mount leaving the resumed session before its table lists the incarnation: a
// lock the process holds after its close is kept as left, or was refused.
func TestALockTakenAfterACloseOfAnAdoptedLockIsLeftWhenTheSessionChanges(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false)))
	hs, ls := a.m.Handles(nil), a.m.Locks(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 1<<40, []byte{2}, 2
	a.m.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{1, 1}})
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks(ls, &a.out)
	a.serve()

	a.ok(a.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh, LockOwner: 1}))
	relock := a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockRead, false))
	a.m.SetSession(8, &a.out)
	a.serve()
	if errno, _ := a.reply(relock); errno == 0 && !slices.ContainsFunc(a.m.leftLocks, func(l Lock) bool { return l.Owner == 1 }) {
		t.Fatalf("owner 1 holds the lock it took after its close, which the mount does not keep as left: %+v", a.m.leftLocks)
	}
}

// holderAfterFoundKey is the floor the next holder takes the lock with, after a successor, planted p,
// whose adopted state lists no lock of the file, found its predecessor's key and changed it to typ.
func holderAfterFoundKey(t *testing.T, p plants, typ uint32) uint64 {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.successor(a.m.Handles(nil), nil)
	a.m.plant = p
	a.m.SetSessions(&chunkstore.SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{7, 9}})
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, typ, false)))
	c := sessionNode(a, 9, chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 9}})
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockRead, false)))
	return heldFloor(c)
}

// A successor whose adopted state lists no lock of a file, as -adopt-older-state may leave it, still
// finds its predecessor's key under its session. An unlock or a downgrade to shared of it raises the
// lock floor as one of a listed lock does.
func TestGivingBackAPredecessorsKeyTheStateDidNotListRaisesTheFloor(t *testing.T) {
	for _, typ := range []uint32{fuseproto.LockUnlock, fuseproto.LockRead} {
		if f := holderAfterFoundKey(t, plants{}, typ); f < 2 {
			t.Errorf("type %d: the next holder names floor %d, below version 2 that committed the successor's incarnation", typ, f)
		}
	}
}

// The sessions model's neg-found-key-unlocked: a successor that takes a key it finds for its own
// raises no floor as it gives it back.
func TestPlantedFoundKeyOwnedNamesTooOldAFloor(t *testing.T) {
	for _, typ := range []uint32{fuseproto.LockUnlock, fuseproto.LockRead} {
		if f := holderAfterFoundKey(t, plants{foundKeyOwned: true}, typ); f != 1 {
			t.Errorf("type %d: with the found key taken for its own, the next holder names floor %d, not its node's 1", typ, f)
		}
	}
}

// A process asks for a shared lock where the daemon finds its predecessor's exclusive key, before the
// node's table lists the daemon: the key stays exclusive until then, so that no reader of another
// session gets in without the lock's floor.
func TestASharedLockOnAFoundExclusiveKeyWaitsForTheListing(t *testing.T) {
	a := newMount(t, Config{})
	ino, fh := a.create(meta.RootInode, "f")
	a.ok(a.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	table := func(version, inc uint64) {
		a.m.SetSessions(&chunkstore.SessionTable{Version: version, Acked: 1, Next: 10, Live: []uint64{7, 9}, Incs: []uint64{inc, 1}})
		if a.m.incWait && a.m.incAt != 0 {
			a.m.incListed(&a.out)
		}
		a.serve()
	}
	hs := a.m.Handles(nil)
	a.reads, a.sent = nil, nil
	a.m = New(a.m.cfg)
	a.m.left = meta.SessionLease
	a.m.nextFh, a.m.lockVal, a.m.inc = 2<<40, []byte{2}, 2
	table(1, 1)
	a.m.adopt(hs, &a.out)
	a.m.adoptLocks(nil, &a.out)
	a.serve()

	u := a.send(lk(fuseproto.OpSetlk, ino, fh, 2, 0, wholeFile, fuseproto.LockRead, false))
	for _, k := range lockKeys(a, ino) {
		if k.Mode != meta.LockExclusive {
			t.Errorf("the key was lowered to mode %d before a table lists the daemon", k.Mode)
		}
	}
	table(2, 2)
	a.ok(u)
	c := sessionNode(a, 9, a.m.sessions)
	c.m.sessions.Acked = 1
	c.ok(c.send(lk(fuseproto.OpSetlk, ino, c.open(ino).Fh, 5, 0, wholeFile, fuseproto.LockRead, false)))
	if f := heldFloor(c); f < 2 {
		t.Errorf("a reader of another session names floor %d, below 2", f)
	}
}
