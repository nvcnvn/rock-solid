package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Reads of a chunk whose newest write waits for a member that answers nothing wait at its primary with it. Reads of another PG of the
// same primary, whose members are all well, go on beside them.
func TestReadsThatWaitForAWriteHoldNoRoomOfAnotherPGsReads(t *testing.T) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	c := newRClusterOn(t, tbl, sim.New(1, set))
	m := newMountClient(c, 1, clientPlants{})
	stopped, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	m.write(stopped)
	m.finish(stopped)
	m.write(well)
	m.finish(well)
	c.runFor(sec)
	read := func(token uint64, ch core.ChunkID, off uint64, n uint32) {
		f := File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}
		m.busy[token] = ch
		m.call(func(ctx *core.Context) {
			if err := m.cl.Read(ctx, token, f, uint64(ch.Index)*core.ChunkSize+off, n, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	c.s.Queue(0, 1, 60*sec)
	m.write(stopped)
	c.runFor(1_000)
	// Another session ends: the mount learns the newer session table, as each disk does, and names it as its floor.
	c.sessions.Version++
	for d := range c.reps {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetSessions(ctx, c.sessions, 0, out) })
	}
	m.cl.SetFloor(c.sessions.Version)
	for i := range uint64(14) {
		read(1<<32+i, stopped, 0, 1<<20)
	}
	c.runFor(1_000)
	for i := range uint64(20) {
		from := c.s.Time()
		read(1<<33+i, well, 0, core.BlockSize)
		for !m.idle(well) && c.s.Time() < from+20*sec {
			c.runFor(1_000)
		}
		d := c.s.Time() - from
		t.Logf("read %d of the PG that is well: %d ms; %d parts of requests open", i, d/1000, m.cl.Pending())
		if d > sec/10 {
			t.Errorf("read %d of 4 KiB beside those that wait took %d ms", i, d/1000)
		}
		c.runFor(200_000)
	}
}
