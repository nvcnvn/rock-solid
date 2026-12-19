package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// #279: disk 1 is the primary of PG 0 and a member of PGs 1 and 2. PG 0's member disk 4 fails a
// write, so PG 0's primary asks for the next interval, which the control plane is slow to give,
// while clients keep sending it whole-chunk writes. The writes it holds meanwhile take a bounded
// share of its pool: the other PGs' writes, which disk 1 logs as a member, are still answered OK.
func TestAPrimaryAskingHoldsABoundedShareOfThePool(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 64<<20, RecoveryReserve(testConfig())
	set.PoolOn = map[uint32]int{4: 1 << 30}
	p := PoolTable{ID: testPool, Replicas: 3, MinLive: 2}
	for _, ds := range [][]uint32{{1, 2, 4}, {2, 1, 3}, {3, 1, 2}, {2, 4, 1}} {
		e := PGEntry{Interval: 1}
		for _, d := range ds {
			e.Members = append(e.Members, Member{Disk: d})
		}
		p.PGs = append(p.PGs, e)
	}
	c := newRClusterOn(t, Table{Epoch: 1, Pools: []PoolTable{p}}, sim.New(1, set))
	c.settle()
	pool := c.s.Node(0).Pool()
	base := pool.Used()
	c.s.Node(3).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	c.runFor(100_000)
	if l := c.reps[0].leads[c.reps[0].lead(pg0)]; !l.asking {
		t.Fatalf("PG 0's primary is not asking after its version failed: %+v", l)
	}
	whole := func(b byte) []byte { return bytes.Repeat([]byte{b}, core.ChunkSize) }
	for i := range uint32(24) {
		c.write(pg0, chunkIn(pg0, 4, 1+i), 0, whole(byte(i)))
		c.runFor(20_000)
	}
	c.runFor(200_000)
	if used := pool.Used() - base; used > pool.Size()/2 {
		t.Errorf("disk 1's pool holds %d MiB more while PG 0 asks", used>>20)
	}
	for _, pg := range []core.PGID{{Pool: testPool, Index: 1}, {Pool: testPool, Index: 2}} {
		for i := range uint32(4) {
			id := c.write(pg, chunkIn(pg, 4, i), 0, whole(byte(i)))
			c.runFor(500_000)
			if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
				t.Errorf("PG %d's write %d through member disk 1 answered %v %+v", pg.Index, i, ok, rp)
			}
		}
	}
}
