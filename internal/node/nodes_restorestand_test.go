package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// sweepingFiles is enough files that a sweep of their volume is under way for a while: with
// purgeFiles, no chunk still holds data by the time every node is stopped.
const sweepingFiles = 64

// standing deletes volume 1 and stops the nodes mid-sweep but for the first stand of them, the one that
// leads the metadata first, which stand still, paused or cut from the voters, through a restore and
// come back off after the others do. Every chunk that held data as the nodes stopped holds it in the
// end, less what safe-operations.md gives up: the punches a node cut off had in flight, and a
// placement group with no copy but on the nodes that stood still.
func standing(t *testing.T, seed uint64, stand int, cutOff bool, off int64) error {
	r := newPurgeRun(t, seed, purgePlants{})
	r.files = sweepingFiles
	if err := r.prepare(); err != nil {
		return err
	}
	kvs := r.export()
	lead, _ := r.leader()
	if lead == nil {
		return fmt.Errorf("at %d no device leads the metadata", r.s.Time())
	}
	still := []*storeRep{lead.sr}
	for _, sr := range r.ns {
		if sr != lead.sr {
			still = append(still, sr)
		}
	}
	still = still[:stand]
	stood := func(sr *storeRep) bool { return slices.Contains(still, sr) }
	first := r.ns[r.rng.Below(uint64(len(r.ns)))]
	r.take = func(dm *devMachine, o *Output) {
		if dm.sr != first && !stood(dm.sr) {
			o.Hands = slices.DeleteFunc(o.Hands, func(h Hand) bool {
				return slices.ContainsFunc(h.Table.Deleting, func(x chunkstore.DeletingVolume) bool { return x.Acked })
			})
		}
	}
	if err := r.deleteVolume(); err != nil {
		return err
	}
	if !r.until(settleWithin, func() bool { d, _ := r.deleting(); return d.Acked }) {
		return fmt.Errorf("at %d the deletion is not acknowledged", r.s.Time())
	}
	if !r.until(settleWithin, r.freed) {
		return fmt.Errorf("at %d no chunk of the volume is freed", r.s.Time())
	}
	r.until(core.Tick(r.rng.Below(1000)), func() bool { return false })
	const away = 60 * Interval
	stands, inFlight := core.Tick(int64(away)+off), 0
	for _, sr := range still {
		if !cutOff {
			r.s.Pause(sr.id, clock.PauseCounted, stands, false)
			continue
		}
		inFlight += 16 * len(sr.dms)
		for i := range r.vs {
			v := uint32(i) + firstVoter
			r.s.Partition(sr.id, v, false)
			r.cuts = append(r.cuts, cut{sr.id, v, r.s.Time() + stands})
		}
	}
	had := slices.DeleteFunc(r.kept(), func(id core.ChunkID) bool {
		return !slices.ContainsFunc(r.ns, func(sr *storeRep) bool {
			return !stood(sr) && slices.ContainsFunc(sr.dms, func(dm *devMachine) bool {
				return dm.dl.D != nil && dm.dl.D.Replica() != nil && member(dm.dl.D.Replica(), 1, id)
			})
		})
	})
	if len(had) == 0 {
		return fmt.Errorf("at %d no chunk of the volume holds data as the nodes stop", r.s.Time())
	}
	for _, sr := range r.ns {
		if !stood(sr) {
			r.s.CrashFor(sr.id, away)
		}
	}
	r.take = nil
	if err := r.restoredFrom(kvs, r.s.Time()+max(away, stands)); err != nil {
		return err
	}
	r.until(20*Interval, func() bool { return false })
	now, lost := r.kept(), 0
	for _, id := range had {
		if !slices.Contains(now, id) {
			lost++
		}
	}
	t.Logf("%d of %d chunks held data when the nodes stopped, %d of those are freed since", len(had), len(r.chunks()), lost)
	if lost > inFlight {
		return fmt.Errorf("%d of %d chunks freed since the restore began, at most %d were on their way", lost, len(had), inFlight)
	}
	if d, ok := r.deleting(); ok {
		return fmt.Errorf("the restored volume is still listed as being deleted: %+v", d)
	}
	return r.inv.Check()
}

// restoredFrom restores the metadata from kvs, loading it once the nodes are back at back.
func (r *purgeRun) restoredFrom(kvs []meta.KV, back core.Tick) error {
	if err := r.restore(); err != nil {
		return err
	}
	if now := r.s.Time(); now < back+Interval {
		r.until(back+Interval-now, func() bool { return false })
	}
	return r.load(kvs)
}

func TestARestoredVolumeKeepsItsChunksWhicheverNodesStoodStill(t *testing.T) {
	for seed := range uint64(2) {
		for stand := range 3 {
			for _, cutOff := range []bool{false, true} {
				if stand == 0 && cutOff {
					continue
				}
				for _, off := range []int64{-6 * int64(Interval), -int64(Interval) / 2, int64(Interval) / 2, 6 * int64(Interval)} {
					if stand == 0 && off != -6*int64(Interval) {
						continue
					}
					t.Run(fmt.Sprintf("seed=%d/stand=%d/cut=%v/off=%d", seed, stand, cutOff, off), func(t *testing.T) {
						if err := standing(t, seed, stand, cutOff, off); err != nil {
							t.Error(err)
						}
					})
				}
			}
		}
	}
}

// A volume the export holds as being deleted, whether swept whole since or not, is swept to its last
// chunk after each of three restores of that export, and so is one restored alive and deleted again.
func TestAVolumeBeingDeletedInTheExportIsFreedAfterEveryRestore(t *testing.T) {
	gone := func(r *purgeRun) func() bool {
		return func() bool {
			_, a := r.leader()
			if a == nil {
				return false
			}
			_, ok := volumeRecord(a, 1)
			return !ok
		}
	}
	for _, mode := range []string{"deleting", "swept", "deleted again"} {
		t.Run(mode, func(t *testing.T) {
			r := newPurgeRun(t, 0, purgePlants{})
			if err := r.prepare(); err != nil {
				t.Fatal(err)
			}
			kvs := r.export()
			if err := r.deleteVolume(); err != nil {
				t.Fatal(err)
			}
			if mode != "deleted again" {
				kvs = r.export()
			}
			if mode == "swept" && !r.until(purgeWithin, gone(r)) {
				t.Fatal("the volume is never swept")
			}
			for i := range 3 {
				const away = 50 * Interval
				for _, sr := range r.ns {
					r.s.CrashFor(sr.id, away)
				}
				if err := r.restoredFrom(kvs, r.s.Time()+away); err != nil {
					t.Fatalf("restore %d: %v", i, err)
				}
				if mode == "deleted again" {
					if err := r.deleteVolume(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !r.until(purgeWithin, gone(r)) {
				d, ok := r.deleting()
				t.Fatalf("at %d the volume's record stays, listed %v %+v", r.s.Time(), ok, d)
			}
			if err := r.volumeHeld(); err != nil {
				t.Fatal(err)
			}
			if !r.until(2*settleWithin, func() bool { _, ok := r.deleting(); return !ok }) {
				d, _ := r.deleting()
				t.Fatalf("at %d the volume is still listed: %+v", r.s.Time(), d)
			}
			if err := r.inv.Check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
