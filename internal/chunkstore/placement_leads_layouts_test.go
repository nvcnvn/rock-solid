package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Leads end whatever changes while they even out: random layouts, pins, a disk added or lost, a pool beside.
func TestLeadsEndUnderRandomChanges(t *testing.T) {
	maxTables, maxPer, worst := 0, 0, 0.0
	for seed := uint64(1); seed <= 60; seed++ {
		r := core.NewRand(seed)
		l := randomLayout(r)
		if l.pool.Data > 0 {
			continue
		}
		l.step(t, l.inputs(allMoves))
		l.settle(t)
		l.table.byDisk()
		pinned := false
		if int(r.Below(2)) == 0 {
			for i := range l.pools().PGs {
				if int(r.Below(8)) == 0 {
					l.pools().PGs[i].Pinned, pinned = true, true
				}
			}
		}
		change := int(r.Below(12))
		per := map[int]int{}
		quiet, n := 0, 0
		for n = 0; quiet < 3; n++ {
			if n > 5000 {
				t.Fatalf("seed %d: no end", seed)
			}
			if n == change && int(r.Below(2)) == 0 {
				l.grow(uint32(int(r.Below(8))), 4, 0)
				per = map[int]int{}
			}
			l.hold()
			in := l.reportAll(1)
			in.Pools[0].Whole = l.pools().Recovered()
			for _, e := range l.pools().PGs {
				for _, m := range e.Members {
					if m.Leaving {
						in.Moves = 0
					}
				}
			}
			was := l.table
			moves := l.step(t, in)
			for i := range l.pools().PGs {
				b, e := &was.Pools[0].PGs[i], &l.pools().PGs[i]
				if b.Members[0].Disk != e.Members[0].Disk && sameDisks(b.Members, e.Members) {
					per[i]++
					maxPer = max(maxPer, per[i])
				}
			}
			if moves == 0 && l.pools().Recovered() && len(l.moving()) == 0 {
				quiet++
			} else {
				quiet = 0
			}
		}
		maxTables = max(maxTables, n)
		if !pinned {
			led, share := l.leads()
			for d, s := range share {
				diff := float64(led[d]) - s
				if diff > worst || -diff > worst {
					worst = max(diff, -diff)
					t.Logf("seed %d: disk %d leads %d, share %.1f of %d disks", seed, d, led[d], s, len(l.disks))
				}
			}
		}
	}
	t.Logf("at most %d tables, %d hand-overs of one PG, %.1f PGs off a share", maxTables, maxPer, worst)
}
