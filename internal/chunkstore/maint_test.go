package chunkstore

import (
	"slices"
	"testing"
)

// A maintenance mark that ends on a silent disk marks its members down in a new interval of each
// PG holding it, as every mark change does, so a node holding the old table refuses its writes or
// reads the new one; planted, the expiry rewrites the running interval's mark in place.
func TestMaintenanceExpiryStartsInterval(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		l := placed(t, nodesOf(rep(3, 64), 4, 1, 1))
		l.disks[0].Mark = MarkMaint
		held := l.raised(t, l.inputs(0))
		if len(held) == 0 {
			t.Fatal("no PG holds disk 0")
		}
		l.disks[0].Mark, l.disks[0].DownSince = MarkDown, l.now
		in := l.inputs(0)
		in.plant.expiryKeepsInterval = planted
		got := l.raised(t, in)
		if want := held; planted {
			if len(got) != 0 {
				t.Fatalf("planted, the expiry raised %v", got)
			}
		} else {
			samePGs(t, "maintenance expired", got, want)
		}
		for _, i := range held {
			if m := l.pools().PGs[i].Members; !slices.ContainsFunc(m, func(m Member) bool { return m.Disk == 0 && m.Mark == MarkDown }) {
				t.Fatalf("PG %d holds %v after the expiry", i, m)
			}
		}
	}
}
