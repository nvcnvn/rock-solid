package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// The leader acts on no recovered report of an interval a member asked to end, whichever of the two it heard first
// (#343): that member restarted, and may hold less than the report says. The table starts the next interval with the
// leaving member still in it, and the next interval's report removes it. With no ask before the removal is proposed
// the report removes it, and an ask that comes while that commit is pending starts no interval.
func TestAnAskToEndAnIntervalOutweighsItsRecoveredReport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		events  string // r the report, a the ask, p the table's proposal
		removed bool
	}{
		{"the ask first", "arp", false},
		{"the report first", "rap", false},
		{"the ask while the removal commits", "rpa", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCtlRun(t)
			in := &ControlInputs{Disks: disks(0, 1, 2, 3), Moves: 1}
			if err := r.ctl.SetPool(1, spec(2, 8), in.Disks); err != nil {
				t.Fatal(err)
			}
			r.step(in)
			r.recoverAll(in)
			pg := core.PGID{Pool: 1}
			old := r.ctl.Table().Entry(pg).Members[1].Disk
			if err := r.ctl.Drain(old, true); err != nil {
				t.Fatal(err)
			}
			pg.Index = 1 << 31
			for range 20 {
				r.settle(in)
				i := slices.IndexFunc(r.ctl.Table().Pools[0].PGs, func(e chunkstore.PGEntry) bool {
					return slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving })
				})
				if i >= 0 {
					pg.Index = uint32(i)
					break
				}
			}
			if pg.Index == 1<<31 {
				t.Fatal("the drain moved no PG")
			}
			was := *r.ctl.Table().Entry(pg)
			f := chunkstore.PGFields{Epoch: r.ctl.Table().Epoch, PG: pg, Interval: was.Interval}
			report := func(iv uint32) {
				g := f
				g.Interval = iv
				r.ctl.Report(&chunkstore.Report{Recovered: []chunkstore.PGReport{{PGFields: g, PGCount: 8}}})
			}
			in.Moves = 0
			for _, ev := range tc.events {
				switch ev {
				case 'r':
					report(was.Interval)
				case 'a':
					r.ctl.Ask(f)
				case 'p':
					if !r.propose(in) {
						t.Fatal("nothing proposed")
					}
				}
			}
			if a := r.answer(); a.Err != nil || a.Result.FailedCheck >= 0 {
				t.Fatalf("the commit answered %+v", a)
			}
			r.settle(in)
			check := func(iv uint32, removed bool) {
				t.Helper()
				e := r.ctl.Table().Entry(pg)
				left := !slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving })
				if e.Interval != iv || left != removed {
					t.Fatalf("from %+v to %+v, want interval %d and the leaving member removed %v", was, e, iv, removed)
				}
			}
			check(was.Interval+1, tc.removed)
			if !tc.removed {
				report(was.Interval + 1)
				r.settle(in)
				check(was.Interval+2, true)
			}
		})
	}
}
