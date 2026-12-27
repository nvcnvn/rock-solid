package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// rewrite has the mount write a block of twos into every chunk of volume 1's files, at block k.
func (r *purgeRun) rewrite(k uint64) {
	block := make([]byte, core.BlockSize)
	for i := range block {
		block[i] = 2
	}
	r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.cout.Reset()
		for i := range purgeFiles {
			f := chunkstore.File{Pool: 1, Volume: 1, Inode: core.InodeID(fileIno(i))}
			for c := range uint64(fileChunks) {
				if err := r.cl.Write(ctx, 1, f, c*core.ChunkSize+k*core.BlockSize, block, false, &r.cout); err != nil {
					r.t.Fatal(err)
				}
			}
		}
		return append(acts, r.cout.Actions...)
	})
}

// volumeHeld reports a chunk of volume 1's files that a member of its PG holds a block of in the
// newest version any store holds, which recovery would spread again.
func (r *purgeRun) volumeHeld() error {
	var err error
	for f := range purgeFiles {
		for c := range uint32(fileChunks) {
			id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(f)), Index: c}
			var newest uint64
			r.stores(func(d *Device) {
				ch, _ := d.Store().Index().Chunk(1, id)
				newest = max(newest, ch.Version)
			})
			r.stores(func(d *Device) {
				ch, _ := d.Store().Index().Chunk(1, id)
				if member(d.Replica(), 1, id) && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0 {
					if ch.Version == newest && err == nil {
						err = fmt.Errorf("disk %d holds %v in its newest version %#x", d.Replica().Disk(), id, newest)
					}
				}
			})
		}
	}
	return err
}

// A volume deleted while a mount still writes its files, a write of every chunk sent just before
// the delete and another once a store's table lists the volume, loses its record once every disk
// swept it, and no store keeps a block of it: the writes ordered before the listing land before
// the sweep, those after it are refused.
func TestADeletedVolumesRecordGoesOnceEveryDiskSweptIt(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	r.written = 0
	r.rewrite(1)
	if err := r.commit("volume 1's delete", 1, func(a *meta.RoundShard) bool { v, ok := volumeRecord(a, 1); return !ok || v.Deleting }, func(fs *meta.FS, a *meta.RoundShard) error {
		v, _ := volumeRecord(a, 1)
		return fs.DeleteVolume(&v)
	}); err != nil {
		t.Fatal(err)
	}
	listed := func() bool {
		ok := false
		r.stores(func(d *Device) {
			ok = ok || slices.ContainsFunc(d.Store().Sessions().Deleting, func(x chunkstore.DeletingVolume) bool { return x.Volume == 1 })
		})
		return ok
	}
	if !r.until(settleWithin, listed) {
		t.Fatalf("at %d no store's table lists volume 1", r.s.Time())
	}
	r.rewrite(2)
	gone := func() bool {
		_, a := r.leader()
		if a == nil {
			return false
		}
		_, ok := volumeRecord(a, 1)
		return !ok
	}
	if !r.until(purgeWithin, gone) {
		r.leads()
		_, a := r.leader()
		v, _ := volumeRecord(a, 1)
		t.Fatalf("at %d volume 1's record is %+v, the stores: %v", r.s.Time(), v, r.volumeHeld())
	}
	if err := r.volumeHeld(); err != nil {
		t.Fatalf("at %d volume 1's record is gone and %v", r.s.Time(), err)
	}
	if !r.until(purgeWithin, func() bool {
		r.handAddrs()
		r.handTable()
		return r.written == 2*purgeFiles*fileChunks
	}) {
		t.Fatalf("%d of the mount's writes answered", r.written)
	}
	if r.purgeErr == nil {
		t.Fatal("no write of the mount's was refused")
	}
	r.purgeErr = nil
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}

// onCtl runs f on the control-plane leader's machine, on its node's loop.
func (r *nodesRun) onCtl(f func(ctx *core.Context, c *meta.Control)) {
	l := r.leader()
	if l < 0 {
		return
	}
	at := core.NodeID{Node: uint32(l) + firstVoter}
	r.s.Node(at.Node).Call(at, func(ctx *core.Context, acts []core.Action) []core.Action {
		if h := r.vs[l].h; h != nil && h.Control() != nil {
			f(ctx, h.Control())
		}
		return acts
	})
}

// deleting is volume 1 as the control-plane leader's session table lists it.
func (r *nodesRun) deleting() (chunkstore.DeletingVolume, bool) {
	l := r.leader()
	if l < 0 || r.vs[l].h == nil || r.vs[l].h.Control() == nil {
		return chunkstore.DeletingVolume{}, false
	}
	ds := r.vs[l].h.Control().SessionTable().Deleting
	i := slices.IndexFunc(ds, func(d chunkstore.DeletingVolume) bool { return d.Volume == 1 })
	if i < 0 {
		return chunkstore.DeletingVolume{}, false
	}
	return ds[i], true
}

// A storage node crashed for good before volume 1's deletion keeps the record while the other
// disks sweep, since its disk may hold a chunk's newest copy. Declared lost while their passes
// are out, it starts a new round once its PGs activated intervals without it, which every other
// disk sweeps, its sweeper of the old round replaced, before the record goes.
func TestALostDiskStartsANewRoundEveryOtherDiskSweeps(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	lost := uint32(firstStore + 2)
	if r.leads().sr.id == lost {
		lost = firstStore
	}
	if !r.until(settleWithin, r.hadThreeVoters) {
		t.Fatalf("at %d the filesystem group has no third voter", r.s.Time())
	}
	r.s.CrashFor(lost, core.Tick(1)<<50)
	if err := r.commit("volume 1's delete", 1, func(a *meta.RoundShard) bool { v, ok := volumeRecord(a, 1); return !ok || v.Deleting }, func(fs *meta.FS, a *meta.RoundShard) error {
		v, _ := volumeRecord(a, 1)
		return fs.DeleteVolume(&v)
	}); err != nil {
		t.Fatal(err)
	}
	var first chunkstore.DeletingVolume
	if !r.until(settleWithin, func() bool { var ok bool; first, ok = r.deleting(); return ok && first.Acked }) {
		t.Fatalf("at %d volume 1's round is not acknowledged: %+v", r.s.Time(), first)
	}
	r.until(2*Interval, func() bool { return false })
	if d, ok := r.deleting(); !ok || d.Swept {
		t.Fatalf("with node %d down, volume 1 is listed %+v", lost, d)
	}
	var disk uint32
	var err error
	r.onCtl(func(_ *core.Context, c *meta.Control) {
		for _, e := range c.Disks() {
			if e.Node == lost {
				disk = e.ID
			}
		}
	})
	if !r.until(settleWithin, func() bool {
		r.onCtl(func(ctx *core.Context, c *meta.Control) { err = c.Lost(ctx.Now, disk) })
		d, _ := r.deleting()
		return err == nil && d.Round > first.Round
	}) {
		d, _ := r.deleting()
		t.Fatalf("at %d disk %d declared lost (%v), volume 1 is listed %+v", r.s.Time(), disk, err, d)
	}
	gone := func() bool {
		_, a := r.leader()
		if a == nil {
			return false
		}
		_, ok := volumeRecord(a, 1)
		return !ok
	}
	if !r.until(purgeWithin, gone) {
		d, _ := r.deleting()
		t.Fatalf("at %d volume 1 is listed %+v", r.s.Time(), d)
	}
	if err := r.volumeHeld(); err != nil {
		t.Fatal(err)
	}
}
