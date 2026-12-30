package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// Nothing is ever deleted, so no punch exists, or files were purged, so their groups hold punches the purger heard answered. Some nodes are paused through a metadata restore and the rest stopped; at the
// end one node is gone for good, before the restore or a while after. Every placement group with min_live members up must serve.
func TestNoPlacementGroupWaitsAfterARestoreWithNoPunchInDoubt(t *testing.T) {
	for _, o := range []struct {
		name   string
		paused int
		dead   string
		purged bool
	}{
		{"none paused, one dead since the restore", 0, "before", false},
		{"one paused, one dead since the restore", 1, "before", false},
		{"one paused, one fails later", 1, "later", false},
		{"all paused, one fails later", 9, "later", false},
		{"one paused, one dead since the restore, files purged before", 1, "before", true},
		{"one paused, one fails later, files purged before", 1, "later", true},
		{"all paused, one fails later, files purged before", 9, "later", true},
	} {
		t.Run(o.name, func(t *testing.T) {
			r := newPurgeRun(t, 1, purgePlants{})
			if err := r.prepare(); err != nil {
				t.Fatal(err)
			}
			r.rep3()
			if o.purged {
				for i := range purgeFiles {
					if err := r.change(i); err != nil {
						t.Fatal(err)
					}
				}
				if !r.until(purgeWithin, r.purged) {
					t.Fatal("the files are never purged")
				}
			}
			r.until(120*Interval, func() bool { return false })
			kvs := r.export()
			const away = 60 * Interval
			const ever = core.Tick(1) << 45
			dead := r.ns[len(r.ns)-1]
			for i, sr := range r.ns {
				switch {
				case sr == dead && o.dead == "before":
					r.s.CrashFor(sr.id, ever)
				case i < o.paused:
					r.s.Pause(sr.id, clock.PauseCounted, away, false)
				default:
					r.s.CrashFor(sr.id, away)
				}
			}
			if err := r.restoredFrom(kvs, r.s.Time()+away); err != nil {
				t.Fatal(err)
			}
			r.until(120*Interval, func() bool { return false })
			look := func(when string) (stuck int) {
				var tbl *chunkstore.Table
				r.onCtl(func(_ *core.Context, c *meta.Control) { tbl = c.Table() })
				total, marks := 0, 0
				for pi := range tbl.Pools {
					p := &tbl.Pools[pi]
					for i := range p.PGs {
						e, live, prim := &p.PGs[i], 0, uint32(0)
						for _, m := range e.Members {
							if m.Mark == chunkstore.MarkUp {
								if live++; prim == 0 {
									prim = m.Disk
								}
							}
						}
						if live < int(p.MinLive) {
							continue
						}
						total++
						pg := core.PGID{Pool: p.ID, Index: uint32(i)}
						active, held := false, []uint32(nil)
						for _, sr := range r.ns {
							for _, dm := range sr.dms {
								if !r.s.Node(sr.id).Up() || dm.dl.D == nil || dm.dl.D.Replica() == nil {
									continue
								}
								rep := dm.dl.D.Replica()
								if rep.Store().Stood(p.ID, uint32(i), uint32(len(p.PGs))) {
									marks++
								}
								if l, ok := rep.Lead(pg, e.Interval); ok {
									active, held = active || l.Active, append(held, rep.PeeringHeld(pg, e.Interval)...)
								}
							}
						}
						if !active {
							stuck++
							if stuck <= 3 {
								t.Logf("%s: PG %v interval %d %+v past %+v does not serve, held for %v", when, pg, e.Interval, e.Members, e.Past, held)
							}
						}
					}
				}
				t.Logf("%s: %d of %d placement groups with min_live members up do not serve; %d marks of the restore left", when, stuck, total, marks)
				return stuck
			}
			n := look("two minutes after the restore")
			if o.dead == "later" {
				r.s.CrashFor(dead.id, ever)
				r.until(120*Interval, func() bool { return false })
				n = look("two minutes after the later failure")
			}
			if n > 0 {
				t.Errorf("%d placement groups do not serve", n)
			}
		})
	}
}
