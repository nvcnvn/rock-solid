package meta

import (
	"math"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// A classed pool's inputs cost about one pass over its table, however many disks of other classes
// hold none of it: with 200 such disks, a pass per disk costs some hundred times that, on every
// step of the leader. Each call is timed right after one pass (naming), at the same moment's load.
func TestAClassedPoolsInputsPassItsTableOnce(t *testing.T) {
	const n, pgs = 200, 4096
	c := &Control{}
	pt := chunkstore.PoolTable{ID: 1, PGs: make([]chunkstore.PGEntry, pgs)}
	for i := range pt.PGs {
		for k := range 3 {
			pt.PGs[i].Members = append(pt.PGs[i].Members, chunkstore.Member{Disk: uint32((i+k)%n + 1)})
		}
	}
	c.table.Pools = []chunkstore.PoolTable{pt}
	var ds []chunkstore.Disk
	for i := range 2 * n {
		class := "ssd"
		if i >= n {
			class = "hdd"
		}
		ds = append(ds, chunkstore.Disk{ID: uint32(i + 1), Class: class})
	}
	cp := PoolRecord{ID: 1, Pool: chunkstore.Pool{DiskClass: "ssd"}}
	ratio := math.Inf(1)
	for range 5 {
		start := time.Now()
		if got := naming(&c.table, 2*n, true); got != 0 {
			t.Fatalf("%d PGs name a disk of class hdd", got)
		}
		pass := time.Since(start)
		start = time.Now()
		got := len(c.poolInputs(cp, ds).Disks)
		ratio = min(ratio, float64(time.Since(start))/float64(pass))
		if got != n {
			t.Fatalf("%d disks in the pool's inputs, want the %d of class ssd", got, n)
		}
	}
	if ratio > 8 {
		t.Fatalf("the pool's inputs beside %d disks of another class took %.0f times one pass over its table", n, ratio)
	}
}
