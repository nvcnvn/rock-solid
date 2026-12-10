package meta

import (
	"math"
	"runtime/debug"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// A classed pool's inputs cost about one pass over its table, however many disks of other classes
// hold none of it: with 200 such disks, a pass per disk costs some hundred times that, on every
// step of the leader. Twenty calls are measured right after twenty passes (naming), in the
// process's CPU time with the collector off, so a runner that deschedules the test moves neither.
func TestAClassedPoolsInputsPassItsTableOnce(t *testing.T) {
	const n, pgs, reps = 200, 4096, 20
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
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	ratio := math.Inf(1)
	for range 5 {
		start := testenv.CPUTime(t)
		for range reps {
			if got := naming(&c.table, 2*n, true); got != 0 {
				t.Fatalf("%d PGs name a disk of class hdd", got)
			}
		}
		pass := testenv.CPUTime(t) - start
		got := 0
		start = testenv.CPUTime(t)
		for range reps {
			got = len(c.poolInputs(cp, ds).Disks)
		}
		ratio = min(ratio, float64(testenv.CPUTime(t)-start)/float64(max(pass, time.Microsecond)))
		if got != n {
			t.Fatalf("%d disks in the pool's inputs, want the %d of class ssd", got, n)
		}
	}
	if ratio > 8 {
		t.Fatalf("the pool's inputs beside %d disks of another class took %.0f times the CPU of one pass over its table", n, ratio)
	}
}
