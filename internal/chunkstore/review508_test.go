package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// heldFlush has a write to a PG with room but for mounts not heard from, then others small writes to another PG, each once the
// last ended, then a flush under a space grant to the first PG. It reports how long the flush took, at most 20 s, and how the
// first write ended.
func heldFlush(t *testing.T, plant replicaPlants, others int) (took core.Tick, done bool, first Status) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = storageLoopPool
	c := newRClusterOn(t, tbl, sim.New(1, set))
	c.replicaPlants = plant
	m := newMountClient(c, 1, clientPlants{})
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.plant = plant
		r.SetPool(testPool, Pool{WriteLimit: 90})
		for d, size := range []uint64{1 << 20, 50_000, 1 << 20} {
			r.SetDisk(uint32(d+1), size, 0)
		}
		r.SetGrants(testPool, 131_072, 131_072)
	})
	put := func(tok uint64, ch core.ChunkID, off uint64, granted bool) {
		m.busy[tok] = ch
		m.call(func(ctx *core.Context) {
			if err := m.cl.Write(ctx, tok, File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}, uint64(ch.Index)*core.ChunkSize+off, make([]byte, core.BlockSize), granted, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	wait := func(tok uint64, within core.Tick) bool {
		for end := c.s.Time() + within; c.s.Time() < end; {
			if _, busy := m.busy[tok]; !busy {
				return true
			}
			c.runFor(200)
		}
		return false
	}
	full, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	put(1<<32, full, 0, false)
	c.runFor(100_000)
	for i := range uint64(others) {
		put(1<<33+i, well, i%64*core.BlockSize, false)
		if !wait(1<<33+i, 5*sec) {
			t.Fatalf("small write %d hangs", i)
		}
	}
	from := c.s.Time()
	put(1<<34, full, core.BlockSize*512, true)
	done = wait(1<<34, 20*sec)
	return c.s.Time() - from, done, m.ends[1<<32]
}

// FAILS on the change under review: past RequestWindow requests of the mount, a write that waits for mounts not heard from
// holds back every later write of its PG, flushes under a grant among them, as a request ID may run no further ahead of
// the oldest outstanding. Refused for space, as on the base, the same write leaves the flush alone.
func TestReview508AWaitingWriteHoldsNoGrantedFlush(t *testing.T) {
	for _, others := range []int{100, RequestWindow + 10} {
		for _, p := range []struct {
			name  string
			plant replicaPlants
		}{{"as on the base (unheardNoSpace)", replicaPlants{unheardNoSpace: true}}, {"as committed", replicaPlants{}}} {
			took, done, first := heldFlush(t, p.plant, others)
			t.Logf("%s, %d writes beside: the granted flush done %v after %d ms; the plain write ended %v", p.name, others, done, took/1000, first)
			if !done {
				t.Errorf("%s, %d writes beside: a flush under a grant still waits after %d s", p.name, others, took/sec)
			}
		}
	}
}
