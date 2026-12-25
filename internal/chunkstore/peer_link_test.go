package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The PGs of one primary peer again after its node's clean restart, and after an empty disk replaced one of theirs, though
// their members' answers, which name each chunk ever written, or the empty disk's missing lists, which name each it lacks, are together
// past a link's queue: sent whole, each second's were lost together with the link, and every PG stayed stopped. The limit is
// the TCP driver's maxQueued scaled down, and so are the pages.
func TestPGsPeerThoughTheirAnswersOrListsTogetherPassALinksQueue(t *testing.T) {
	t.Parallel()
	const pgs, limit = 8, 48 << 10
	cut, whole := peerSizes{page: 40, part: 100, window: 4, pgs: 2}, 1<<20
	for _, tc := range []struct {
		name    string
		chunks  uint32
		sizes   peerSizes
		replace bool
		stays   bool
	}{
		{"restart, answers whole and short", 450, peerSizes{whole, whole, whole, whole}, false, false},
		{"restart, answers whole", 1200, peerSizes{whole, whole, whole, whole}, false, true},
		{"restart, in pages", 1200, cut, false, false},
		{"replaced disk, lists whole", 4800, peerSizes{cut.page, whole, whole, whole}, true, true},
		{"replaced disk, in parts", 4800, cut, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tbl := rtable(pgs, 2)
			for i := range tbl.Pools[0].PGs {
				tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
			}
			tbl.Pools = append(tbl.Pools, PoolTable{ID: testPool + 1, Replicas: 1, MinLive: 1, PGs: []PGEntry{{Members: []Member{{Disk: 4}}, Interval: 1}}})
			set := sim.DefaultSettings()
			set.LinkQueue = limit
			// A loop answers all the requests of one read before it writes to any link; here each comes in a pass of its
			// own, so the network's delay keeps their answers together.
			set.NetDelay, set.FailAfter = 5_000, 50_000
			c := newRClusterOn(t, tbl, sim.New(1, set))
			c.sizes = tc.sizes
			for _, r := range c.reps {
				r.pager.peerSizes = tc.sizes
			}
			for i := range tc.chunks {
				ch := core.ChunkID{Volume: 1, Inode: core.InodeID(i) + 1}
				c.until(c.write(core.PGID{Pool: testPool, Index: core.PGIndexOf(ch.Hash(), pgs)}, ch, 0, []byte{1}))
			}
			c.settle()
			if tc.replace {
				// The lists leave one a pass, each once its PG has decided: a congested way there keeps them together.
				c.s.Queue(0, 3, 100_000)
			} else {
				c.s.CrashRandom(0)
				c.s.Restart(0)
			}
			c.publish(c.next(func(t *Table) {
				for i := range uint32(pgs) {
					setInterval(t, core.PGID{Pool: testPool, Index: i}, 2)
					if tc.replace {
						t.Pools[0].PGs[i].Members[2].Disk = 4
					}
				}
			}), false)
			c.runFor(60_000_000)
			stopped := 0
			for i := range c.table.Pools[0].PGs {
				if !c.pgActive(&c.table.Pools[0], i) {
					stopped++
				}
			}
			if stopped > 0 != tc.stays {
				t.Errorf("a minute after, with every node up, %d of %d PGs are stopped, want some: %v; %d links closed for a full queue", stopped, pgs, tc.stays, c.s.LinksFull())
			}
		})
	}
}
