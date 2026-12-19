package fsclient

import (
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

	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.plant = p
	g.Resume(9, 2, fuseproto.Params{}, c.m.Handles(nil), c.m.Locks(nil), c.m.floor)
	out := &MountOutput{}
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}})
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
