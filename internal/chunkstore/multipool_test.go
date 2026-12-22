package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// twoPools is a cluster of four disks on the real control plane holding two rep3 pools, of four PGs and of otherPGs,
// placed on the same disks, with volume v of pool v's chunks written.
type twoPools struct {
	a      *authority
	c      *rcluster
	r      *soleRun
	chunks map[core.PGID][]core.ChunkID
}

const otherPool = testPool + 1

func newTwoPools(t *testing.T, otherPGs uint32) *twoPools {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	a := &authority{pool: Pool{Replicas: 3, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 4},
		down: map[uint32]core.Tick{}, drain: map[uint32]bool{}, opened: map[uint32][]OpenedLog{}}
	realControl(t, a, 4)
	c := newRClusterOnDisks(t, a.addPool(otherPGs), sim.New(1, sim.DefaultSettings()), nil, geo)
	a.attach(c)
	x := &twoPools{a: a, c: c, r: &soleRun{c: c, a: a, isolated: map[uint32]bool{}, acked: map[core.ChunkID]uint64{}}, chunks: map[core.PGID][]core.ChunkID{}}
	for _, pool := range []core.PoolID{testPool, otherPool} {
		pgs := x.pgs(pool)
		for i, n := uint32(0), uint32(0); n < 3*pgs; i++ {
			ch := core.ChunkID{Volume: 1, Inode: 7, Index: i}
			if pg := (core.PGID{Pool: pool, Index: core.PGIndexOf(ch.Hash(), pgs)}); len(x.chunks[pg]) < 3 {
				x.chunks[pg] = append(x.chunks[pg], ch)
				n++
			}
		}
	}
	x.each(func(pg core.PGID, ch core.ChunkID) {
		if id := c.write(pg, ch, 0, x.data(pg.Pool, ch)); c.status(id) != StatusOK {
			t.Fatalf("the write of %v in %v answered %v", ch, pg, c.reply(id).Status)
		}
	})
	return x
}

// addPool has a's real control plane place a second pool of pgs PGs on the same disks, its other
// settings the first's, and returns the table then committed.
func (a *authority) addPool(pgs uint32) Table {
	p := a.pool
	spec := PoolSpec{Replicas: &p.Replicas, MinLive: &p.MinLive, FailureDomain: p.FailureDomain, MaxPerDomain: &p.MaxPerDomain,
		Locality: p.Locality, Overcommit: &p.Overcommit, WriteLimit: &p.WriteLimit, PGCount: &pgs}
	if err := a.cp.SetPool(otherPool, spec); err != nil {
		a.t.Fatal(err)
	}
	a.cp.Commit(0, 0)
	return a.committed()
}

func (x *twoPools) pgs(pool core.PoolID) uint32 {
	return uint32(len(x.c.table.pool(pool).PGs))
}

// each calls f with every chunk written, in pool and PG order.
func (x *twoPools) each(f func(core.PGID, core.ChunkID)) {
	for _, pool := range []core.PoolID{testPool, otherPool} {
		for i := range x.pgs(pool) {
			pg := core.PGID{Pool: pool, Index: i}
			for _, ch := range x.chunks[pg] {
				f(pg, ch)
			}
		}
	}
}

func (x *twoPools) data(pool core.PoolID, ch core.ChunkID) []byte {
	return bytes.Repeat([]byte{byte(pool), byte(ch.Index)}, 4*core.BlockSize/2)
}

// check reads every chunk written back from its PG's primary.
func (x *twoPools) check(t *testing.T) {
	t.Helper()
	x.each(func(pg core.PGID, ch core.ChunkID) {
		id := x.c.read(pg, ch, 0, 4*core.BlockSize, x.c.primary(pg))
		rp, ok := x.r.answered(id, 5_000_000)
		if !ok || rp.Status != StatusOK {
			t.Fatalf("the read of %v in %v answered %+v", ch, pg, rp)
		}
		if got := x.c.cl.data[id][:4*core.BlockSize]; !bytes.Equal(got, x.data(pg.Pool, ch)) {
			t.Fatalf("%v in %v reads %d, not %d", ch, pg, got[:4], x.data(pg.Pool, ch)[:4])
		}
	})
}

// Two pools placed on the same four disks, a disk lost and both pools' PGs refilled: each pool's
// chunks read back whole, each indexed under its own pool on every member.
func TestTwoPoolsOnTheSameDisksKeepTheirChunksAcrossARefill(t *testing.T) {
	for _, pgs := range []uint32{4, 2, 1} {
		t.Run(fmt.Sprint(pgs), func(t *testing.T) { testTwoPoolsRefill(t, pgs) })
	}
}

func testTwoPoolsRefill(t *testing.T, pgs uint32) {
	x := newTwoPools(t, pgs)
	x.check(t)
	const lost = 4
	x.r.lose(lost)
	for i := 0; x.r.lost(lost) != nil; i++ {
		if i == 30 {
			t.Fatalf("disk %d never declared lost", lost)
		}
		x.r.tick(1_000_000)
	}
	recovered := func() bool {
		tbl, _ := x.a.cp.Table()
		return !slices.ContainsFunc(tbl.Pools, func(p PoolTable) bool { return !p.Recovered() })
	}
	for i := 0; !recovered(); i++ {
		if i == 60 {
			t.Fatal("the refill did not complete in 60 s")
		}
		x.r.tick(1_000_000)
	}
	x.check(t)
	x.each(func(pg core.PGID, ch core.ChunkID) {
		for _, m := range x.c.table.Entry(pg).Members {
			if got, ok := x.c.reps[x.c.node(m.Disk)].Store().Index().Chunk(pg.Pool, ch); !ok || got.Whole == 0 || got.ListedIn != 0 {
				t.Errorf("disk %d holds %v of %v as %+v", m.Disk, ch, pg, got)
			}
		}
	})
}
