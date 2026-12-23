package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review of #279: disk 1 leads PGs 0 and 1 and is a member of PGs 2 and 3. Both PGs it leads ask at
// once (members 4 and 5 fail a write); clients send each 24 whole chunks. The held writes of both
// take half the clients' share of disk 1's pool together, not half each; once PG 1 is answered, its writes
// are answered OK while PG 0 still asks and holds its share.
func TestTwoAskingPrimariesShareOneBoundAndTheAnsweredOneWrites(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 64<<20, RecoveryReserve(testConfig())
	set.PoolOn = map[uint32]int{4: 1 << 30, 5: 1 << 30}
	p := PoolTable{ID: testPool, Replicas: 3, MinLive: 2}
	for _, ds := range [][]uint32{{1, 2, 4}, {1, 3, 5}, {2, 1, 3}, {3, 1, 2}} {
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
	pg1 := core.PGID{Pool: testPool, Index: 1}
	for _, n := range []uint32{3, 4} {
		c.s.Node(n).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	}
	c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	c.write(pg1, chunkIn(pg1, 4, 0), 0, []byte{1})
	c.runFor(100_000)
	for _, pg := range []core.PGID{pg0, pg1} {
		if l := c.reps[0].leads[c.reps[0].lead(pg)]; !l.asking {
			t.Fatalf("PG %d's primary is not asking: %+v", pg.Index, l)
		}
	}
	whole := func(b byte) []byte { return bytes.Repeat([]byte{b}, core.ChunkSize) }
	for i := range uint32(24) {
		c.write(pg0, chunkIn(pg0, 4, 1+i), 0, whole(byte(i)))
		c.runFor(10_000)
		c.write(pg1, chunkIn(pg1, 4, 1+i), 0, whole(byte(i)))
		c.runFor(10_000)
	}
	c.runFor(200_000)
	held := c.reps[0].heldBytes(&core.Context{Pool: pool})
	t.Logf("held %d MiB, pool used %d MiB more, size %d MiB", held>>20, (pool.Used()-base)>>20, pool.Size()>>20)
	if most := pool.Size() / clientShare / idleShare; held > most {
		t.Errorf("disk 1's two asking primaries hold %d MiB, past %d", held>>20, most>>20)
	}
	c.publish(c.next(func(tb *Table) { mark(tb, pg1, 5, MarkDown) }), true)
	c.settle()
	if l := c.reps[0].leads[c.reps[0].lead(pg1)]; !l.active || l.asking {
		t.Fatalf("PG 1's primary is not active after its interval: %+v", l)
	}
	if l := c.reps[0].leads[c.reps[0].lead(pg0)]; !l.asking || len(l.held) == 0 {
		t.Fatalf("PG 0's primary no longer asks and holds: asking %v, %d held", l.asking, len(l.held))
	}
	for i := range uint32(4) {
		id := c.write(pg1, chunkIn(pg1, 4, 100+i), 0, whole(byte(i)))
		c.runFor(500_000)
		if rp, ok := c.cl.replies[id]; !ok || rp.Status != StatusOK {
			t.Errorf("PG 1's write %d after its answer: %v %+v", i, ok, rp)
		}
	}
}
