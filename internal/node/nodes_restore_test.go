package node

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// export is every pair the filesystem group's leader holds.
func (r *purgeRun) export() []meta.KV {
	r.leads()
	_, a := r.leader()
	var kvs []meta.KV
	var sc meta.ScanResult
	for start := []byte{meta.SpaceVolume}; ; start = append(slices.Clone(sc.KVs[len(sc.KVs)-1].Key), 0) {
		if err := a.Shard().State().Scan(start, nil, 256, &sc); err != nil {
			r.t.Fatal(err)
		}
		for _, kv := range sc.KVs {
			kvs = append(kvs, meta.KV{Key: slices.Clone(kv.Key), Value: slices.Clone(kv.Value)})
		}
		if !sc.More {
			return kvs
		}
	}
}

// restore replaces the filesystem group by an empty one, as AdminRestore does, once the control
// plane takes it.
func (r *purgeRun) restore() error {
	err := errors.New("no leader")
	if !r.until(60*Interval, func() bool {
		r.onCtl(func(_ *core.Context, c *meta.Control) { _, err = c.RestoreGroups(0) })
		return err == nil
	}) {
		return fmt.Errorf("at %d the restore is refused: %w", r.s.Time(), err)
	}
	old := r.group
	if !r.until(settleWithin, func() bool {
		r.onCtl(func(_ *core.Context, c *meta.Control) { r.group = c.ShardMap().Groups[1].ID })
		return r.group > old
	}) {
		return fmt.Errorf("at %d the restore has not committed", r.s.Time())
	}
	return nil
}

// load fills the restored group with kvs and opens it.
func (r *purgeRun) load(kvs []meta.KV) error {
	const l = meta.Load(9)
	begin := l.Begin()
	txns := []meta.Txn{begin}
	for part := range slices.Chunk(kvs, 32) {
		t := meta.Txn{Ops: []meta.Op{l.Check()}}
		for _, kv := range part {
			t.Ops = append(t.Ops, meta.Put(kv.Key, meta.RestoreValue(kv.Key, kv.Value, r.group-runGroup-1)))
		}
		txns = append(txns, t)
	}
	for i, t := range append(txns, l.End()) {
		last := t.Ops[len(t.Ops)-1]
		if err := r.commit(fmt.Sprintf("the load's Txn %d", i), 1, func(a *meta.RoundShard) bool { v, ok := get(a, last.Key); return ok && slices.Equal(v, last.Value) }, func(fs *meta.FS, _ *meta.RoundShard) error {
			fs.Txn = t
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (r *purgeRun) chunks() []core.ChunkID {
	var ids []core.ChunkID
	for f := range r.files {
		for c := range uint32(fileChunks) {
			ids = append(ids, core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(f)), Index: c})
		}
	}
	return ids
}

// kept is each chunk of volume 1's files that holds a block in the newest version any running store
// of its PG's members took, logged or not: a punch a store took before it stopped may still free its
// chunk when the PG's members peer.
func (r *purgeRun) kept() []core.ChunkID {
	return slices.DeleteFunc(r.chunks(), func(id core.ChunkID) bool {
		var newest uint64
		live := false
		r.stores(func(d *Device) {
			if v := d.Store().Newest(1, id); member(d.Replica(), 1, id) && v >= newest {
				ch, _ := d.Store().Index().Chunk(1, id)
				newest, live = v, ch.Version == v && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0
			}
		})
		return !live
	})
}

// freed reports whether no store holds a block of some chunk of volume 1's files.
func (r *purgeRun) freed() bool {
	return slices.ContainsFunc(r.chunks(), func(id core.ChunkID) bool {
		held := false
		r.stores(func(d *Device) { held = held || len(d.Store().Index().Extents(nil, 1, id, 0)) != 0 })
		return !held
	})
}

func (r *purgeRun) deleteVolume() error {
	return r.commit("volume 1's delete", 1, func(a *meta.RoundShard) bool { v, ok := volumeRecord(a, 1); return !ok || v.Deleting }, func(fs *meta.FS, a *meta.RoundShard) error {
		v, _ := volumeRecord(a, 1)
		return fs.DeleteVolume(&v)
	})
}

// An operator deletes a volume by mistake, stops the storage nodes while their disks free its chunks,
// and restores the metadata exported before: every chunk that still held data when the nodes stopped
// holds it from then on. One disk has swept by then, the others are yet to hear that they may. A node
// that only stands still, the one that led the metadata, comes back after the restore with the old
// table and reads what waited for it: that it may sweep. Deleted again, the volume is swept to its last
// chunk.
func TestARestoredVolumeKeepsEveryChunkItsDeletionHadNotFreed(t *testing.T) {
	for _, stands := range []bool{false, true} {
		t.Run(fmt.Sprintf("stands=%v", stands), func(t *testing.T) {
			var r *purgeRun
			var still *storeRep
			// Node 5 has two of the four disks, so a copy of every PG: while it stands still no sweep commits.
			for seed := uint64(0); seed < 20 && (still == nil || still == r.ns[1]); seed++ {
				r = newPurgeRun(t, seed, purgePlants{})
				if err := r.prepare(); err != nil {
					t.Fatal(err)
				}
				dm := r.leads()
				still = dm.sr
			}
			kvs := r.export()
			first := r.ns[0]
			if first == still {
				first = r.ns[2]
			}
			r.take = func(dm *devMachine, o *Output) {
				if dm.sr != first && !(stands && dm.sr == still) {
					o.Hands = slices.DeleteFunc(o.Hands, func(h Hand) bool {
						return slices.ContainsFunc(h.Table.Deleting, func(x chunkstore.DeletingVolume) bool { return x.Acked })
					})
				}
			}
			if err := r.deleteVolume(); err != nil {
				t.Fatal(err)
			}
			const away = 50 * Interval
			if !r.until(settleWithin, func() bool { d, _ := r.deleting(); return d.Acked }) {
				t.Fatalf("at %d the volume's deletion is not acknowledged", r.s.Time())
			}
			if stands {
				r.s.Pause(still.id, clock.PauseCounted, away, false)
			}
			if !r.until(settleWithin, r.freed) {
				t.Fatalf("at %d no chunk of the volume is freed", r.s.Time())
			}
			had, all := r.kept(), len(r.chunks())
			if len(had) == 0 {
				t.Fatal("the sweep had punched every chunk when the first was freed")
			}
			for _, sr := range r.ns {
				if !stands || sr != still {
					r.s.CrashFor(sr.id, away)
				}
			}
			r.take = nil
			back := r.s.Time() + away
			if err := r.restore(); err != nil {
				t.Fatal(err)
			}
			if r.s.Time() >= back-Interval {
				t.Fatal("the restore took longer than the nodes were away")
			}
			r.until(back+Interval-r.s.Time(), func() bool { return false })
			if err := r.load(kvs); err != nil {
				t.Fatal(err)
			}
			r.until(20*Interval, func() bool { return false })
			now := r.kept()
			t.Logf("%d of %d chunks held data when the nodes stopped, %d do now", len(had), all, len(now))
			for _, id := range had {
				if !slices.Contains(now, id) {
					t.Errorf("%v held data when the restore began and is freed since", id)
				}
			}
			if d, ok := r.deleting(); ok {
				t.Errorf("the control plane still lists the restored volume as being deleted: %+v", d)
			}
			if t.Failed() {
				return
			}
			if err := r.deleteVolume(); err != nil {
				t.Fatal(err)
			}
			if !r.until(purgeWithin, func() bool {
				_, a := r.leader()
				if a == nil {
					return false
				}
				_, ok := volumeRecord(a, 1)
				return !ok
			}) {
				d, _ := r.deleting()
				t.Fatalf("at %d the volume deleted again is listed %+v", r.s.Time(), d)
			}
			if err := r.volumeHeld(); err != nil {
				t.Fatal(err)
			}
			if err := r.inv.Check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A file deleted after the export comes back with a restore, and a purge of it may be under way: the
// punches its purger sent and got no answer to, whose node stands still through the restore, free
// nothing of it afterwards, whatever its clocks counted. With late, that node hears the new placement table
// some time before the shard map that closes its purger's replica, so a purger whose clocks showed no pause
// sends them again to the primaries of now. Planted, no storage node is told which groups' purgers the
// restore ended: that purger frees chunks of the file, and so does one whose client is kept past its lease
// and gives up no punch.
func TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile(t *testing.T) {
	for _, c := range []struct {
		name         string
		stop         clock.Stop
		plant        purgePlants
		late, unsaid bool
	}{
		{"counted", clock.PauseCounted, purgePlants{}, false, false},
		{"frozen", clock.PauseFrozen, purgePlants{}, false, false},
		{"suspended", clock.Suspend, purgePlants{}, false, false},
		{"counted, late", clock.PauseCounted, purgePlants{}, true, false},
		{"frozen, late", clock.PauseFrozen, purgePlants{}, true, false},
		{"suspended, late", clock.Suspend, purgePlants{}, true, false},
		{"planted unsaid", clock.PauseFrozen, purgePlants{}, true, true},
		{"planted client", clock.PauseCounted, purgePlants{keepClient: true, waitsAlways: true}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newPurgeRun(t, 0, c.plant)
			if err := r.prepare(); err != nil {
				t.Fatal(err)
			}
			kvs := r.export()
			dm := r.leads()
			still, lost := dm.sr, 0
			r.hold = func(dm *devMachine, a *core.Action) bool {
				var u chunkstore.Update
				if k, err := chunkstore.Peek(a.Msg.Inline()); err != nil || k != chunkstore.KindPunch || chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) != nil {
					return false
				}
				lost++
				return true
			}
			for i := range purgeFiles {
				if err := r.change(i); err != nil {
					t.Fatal(err)
				}
			}
			if !r.until(settleWithin, func() bool { return lost > 0 }) {
				t.Fatal("no punch was sent")
			}
			const away = 50 * Interval
			r.s.Pause(still.id, c.stop, away, false)
			had := r.kept()
			for _, sr := range r.ns {
				if sr != still {
					r.s.CrashFor(sr.id, away)
				}
			}
			r.hold = nil
			back := r.s.Time() + away
			r.take = func(dm *devMachine, o *Output) {
				if c.late && dm.sr == still && r.s.Time() < back+10*Interval {
					o.Member = false
				}
				if c.unsaid {
					for i := range o.Hands {
						o.Hands[i].Table.Purgers = 0
					}
				}
			}
			if err := r.restore(); err != nil {
				t.Fatal(err)
			}
			r.until(back+Interval-r.s.Time(), func() bool { return false })
			if err := r.load(kvs); err != nil {
				t.Fatal(err)
			}
			r.until(20*Interval, func() bool { return false })
			now := r.kept()
			t.Logf("%d punches lost, %d chunks held data when the nodes stopped, %d do now", lost, len(had), len(now))
			freed := slices.DeleteFunc(slices.Clone(had), func(id core.ChunkID) bool { return slices.Contains(now, id) })
			if (len(freed) > 0) != c.unsaid {
				t.Errorf("freed since the restore began: %v", freed)
			}
		})
	}
}
