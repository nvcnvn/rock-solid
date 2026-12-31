package chunkstore

import (
	"cmp"
	"fmt"
	"slices"
	"testing"
)

// leads counts the PGs each disk leads, and gives each disk's share: the sum of 1/n over its PGs of n members.
func (l *layout) leads() (led map[uint32]int, share map[uint32]float64) {
	led, share = map[uint32]int{}, map[uint32]float64{}
	for i := range l.pools().PGs {
		e := &l.pools().PGs[i]
		if d, ok := e.primary(); ok {
			led[d]++
		}
		for _, m := range e.Members {
			share[m.Disk] += 1 / float64(len(e.Members))
		}
	}
	return led, share
}

// evenLeads fails unless every disk leads its share of PGs within two.
func (l *layout) evenLeads(t *testing.T, name string) {
	t.Helper()
	led, share := l.leads()
	for d, s := range share {
		if diff := float64(led[d]) - s; diff > 2 || diff < -2 {
			t.Errorf("%s: disk %d leads %d PGs, its share %.1f (all: %v)", name, d, led[d], s, led)
		}
	}
}

func TestANewPoolsLeadsAreEven(t *testing.T) {
	for _, w := range []int{1, 2, 3} {
		for _, n := range []int{1, 2, 3, 4, 5, 6, 7, 9, 12} {
			placed(t, nodesOf(rep(w, 256), n, 1, 8)).evenLeads(t, fmt.Sprintf("rep%d on %d disks", w, n))
		}
	}
	placed(t, nodesOf(rep(3, 256), 3, 4, 8)).evenLeads(t, "4 disks a node")
	for name, l := range capacityLayouts() {
		placed(t, l).evenLeads(t, name)
	}
}

// byDisk orders every PG's members by disk ID, the lowest disk its primary: the start scripted runs name their primary by, and near what pools made before placement spread leads have.
func (t *Table) byDisk() {
	for i := range t.Pools {
		for j := range t.Pools[i].PGs {
			slices.SortFunc(t.Pools[i].PGs[j].Members, func(a, b Member) int { return cmp.Compare(a.Disk, b.Disk) })
		}
	}
}
