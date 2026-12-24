package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// #508: a disk at 88% of a 90% limit has room, but not for the 20 blocks its pool's grants count. While some of them stand
// for mounts the leader has not heard from, and the rest leave room, a write is refused for its client to send again, and
// the disk's facts say so; it is refused for space once the grants known fill the disk, or the data does. What passes a
// full pool passes here too, and no more is admitted: a recovery copy is held to the whole.
func TestAWriteWaitsWhileOnlyMountsNotHeardFromFillThePool(t *testing.T) {
	t.Parallel()
	c := admitCluster(t, 90)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	for i, x := range []struct {
		live, grants, unheard uint64
		want                  Status
		why                   string
	}{
		{880, 20, 20, StatusRefused, RefusedUnheard}, {880, 20, 1, StatusRefused, RefusedUnheard}, {880, 20, 0, StatusNoSpace, RefusedLimit},
		{895, 20, 16, StatusRefused, RefusedUnheard}, {895, 20, 15, StatusNoSpace, RefusedLimit}, {896, 20, 17, StatusRefused, RefusedUnheard},
		{896, 20, 16, StatusNoSpace, RefusedLimit}, {900, 20, 20, StatusNoSpace, RefusedLimit}, {880, 19, 19, StatusOK, RefusedLimit},
	} {
		fill := func() {
			c.xFills(x.live)
			c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetGrants(testPool, x.grants, x.unheard) })
		}
		fill()
		id := c.write(pg0, ch, uint32(4+i)*core.BlockSize, []byte{1})
		st := c.status(id)
		if v := c.reps[0].Store().FillView(); st != x.want || v.Refused != x.why {
			t.Fatalf("X at %d with %d granted, %d of them for mounts not heard from: %v, facts %q, want %v, %q", x.live, x.grants, x.unheard, st, v.Refused, x.want, x.why)
		}
		if rp := c.reply(id); st == StatusRefused && (rp.Epoch != c.table.Epoch || rp.Interval == 0) {
			t.Fatalf("refused as %+v, which has its client wait for a table newer than %d", rp, c.table.Epoch)
		}
		fill()
		if st := c.status(c.update(c.pgFields(pg0), ch, 0, []byte{2}, 0, nil)); st != StatusOK {
			t.Fatalf("an overwrite: %v", st)
		}
		fill()
		if st := c.status(c.update(c.pgFields(pg0), ch, 40*core.BlockSize, []byte{1}, 0, func(u *Update) { u.Granted = true })); st != StatusOK {
			t.Fatalf("a granted flush: %v", st)
		}
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		_, e := r.table.entry(pg0)
		for _, unheard := range []uint64{0, 200} {
			r.SetGrants(testPool, 200, unheard)
			r.disk(3).live, r.disk(3).copied = 401, 0
			r.disk(3).blocks = 401 + core.BlocksPerChunk + (1+ReuseBudget)*200 - 1
			if r.noRoom(ctx, e, 1<<2)&(1<<2) == 0 {
				t.Errorf("a copy goes to a disk short of the room of 200 blocks granted, %d of them for mounts not heard from", unheard)
			}
			if r.disk(3).blocks++; r.noRoom(ctx, e, 1<<2)&(1<<2) != 0 {
				t.Errorf("a copy finds no room though the grants leave it, %d of them for mounts not heard from", unheard)
			}
		}
	})
}

// waitRun has a mount send 14 MiB of writes, more than a link takes, to a PG with room but for mounts not heard from, and
// then small ones to another PG of the same primary, beside them. It reports whether the first all waited, how long the
// slowest of the others took, and how the first ended once the mounts were heard from 20 s later.
func waitRun(t *testing.T, plant replicaPlants) (waited bool, slowest core.Tick, ends []Status) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = storageLoopPool
	c := newRClusterOn(t, tbl, sim.New(1, set))
	c.replicaPlants = plant
	m := newMountClient(c, 1, clientPlants{})
	grants := func(blocks, unheard uint64) {
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			r.plant = plant
			r.SetPool(testPool, Pool{WriteLimit: 90})
			for d, size := range []uint64{1 << 20, 50_000, 1 << 20} {
				r.SetDisk(uint32(d+1), size, 0)
			}
			r.SetGrants(testPool, blocks, unheard)
		})
	}
	grants(131_072, 131_072)
	full, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	data := bytes.Repeat([]byte{9}, 1<<20)
	for i := range uint64(14) {
		f := File{Pool: testPool, Volume: full.Volume, Inode: full.Inode}
		m.busy[1<<32+i] = full
		m.call(func(ctx *core.Context) {
			if err := m.cl.Write(ctx, 1<<32+i, f, uint64(full.Index)*core.ChunkSize+i%4<<20, data, false, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	waited = true
	for end := c.s.Time() + 20*sec; c.s.Time() < end; {
		from := c.s.Time()
		m.write(well)
		m.finish(well)
		slowest = max(slowest, c.s.Time()-from)
		waited = waited && len(m.busy) == 14
		c.runFor(100_000)
	}
	grants(0, 0)
	c.runFor(ClientRetryMax + sec)
	for i := range uint64(14) {
		if _, busy := m.busy[1<<32+i]; busy {
			t.Fatalf("write %d still waits %d ms after the mounts were heard from", i, (ClientRetryMax+sec)/1000)
		}
		ends = append(ends, m.ends[1<<32+i])
	}
	return waited, slowest, ends
}

// Writes that wait for mounts not heard from hold no room on their link, however often they go again: another PG's writes
// go on beside them. Each ends OK within the client's longest wait between two sends once the mounts were heard from; a
// primary that counts those mounts as grants it knows fails them all for space.
func TestWritesThatWaitForMountsLeaveTheirLinkToOthersAndEndOnceTheyAreHeardFrom(t *testing.T) {
	t.Parallel()
	waited, slowest, ends := waitRun(t, replicaPlants{})
	if !waited || slowest > sec {
		t.Errorf("all 14 writes waited: %v; the slowest write beside them took %d ms", waited, slowest/1000)
	}
	for i, st := range ends {
		if st != StatusOK {
			t.Errorf("write %d, which waited, ended %v", i, st)
		}
	}
	waited, _, ends = waitRun(t, replicaPlants{unheardNoSpace: true})
	for i, st := range ends {
		if waited || st != StatusNoSpace {
			t.Errorf("planted, write %d ended %v", i, st)
		}
	}
}
