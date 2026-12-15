package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The receiving side of #194: primary disk 2 lacks chunk X, so write W to it is held until X's
// recovery, whose image comes from disk 1. With disk 2's pool full outside the reserve, as the
// writes held for X fill it, disk 2 cannot take the image in (the sim drops it, a daemon's link
// holds it back) and W waits for ever. Disk 2 now takes the image into its reserve and logs it from
// there; W, released with that room still full, may be refused for want of its fan-out copy, which
// its client sends again.
func TestARecoveryAtAPrimaryLackingTheChunkTakesInItsImage(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 1}, {Disk: 2, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 32<<20, RecoveryReserve(testConfig())
	c := newRClusterOn(t, tbl, sim.New(1, set))
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 2, 1)
	c.reps[1].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	data := bytes.Repeat([]byte{8}, core.BlockSize)
	w := c.write(pg0, ch, 0, data)
	c.runFor(RetryAfter / 4)
	pool, filler := c.s.Node(1).Pool(), c.fillPool(1)
	c.reps[1].plant.noRecovery = false
	c.runFor(RetryAfter / 2)
	c.settle()
	for _, d := range []int{1, 2} {
		c.blockIs(d, ch, 1, 1)
		if x := c.listed(d, ch); x.ListedIn != 0 {
			t.Fatalf("disk %d holds %+v", d+1, x)
		}
	}
	if rp := c.reply(w); rp.Status == StatusRefused {
		for _, b := range filler {
			pool.Free(b)
		}
		c.resend(w, pg0, ch, 0, data)
		c.until(w)
	}
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the held write answered %+v", rp)
	}
	for _, d := range []int{1, 2} {
		c.blockIs(d, ch, 0, 8)
	}
}

// fillPool takes every block of node n's pool outside the reserve, as writes held for a recovery
// do, and returns the buffers.
func (c *rcluster) fillPool(n int) []core.IOBuf {
	var held []core.IOBuf
	for pool := c.s.Node(uint32(n)).Pool(); ; {
		b, err := pool.Alloc(core.BlockSize)
		if err != nil {
			return held
		}
		held = append(held, b)
	}
}

// Two recoveries cross (#204's F3): disk 1 leads PG A lacking its chunk X, whose only copy is disk
// 2's, and disk 2 leads PG B lacking chunk Y, whose only copy is disk 1's, each holding a client
// write until its chunk recovers, with both pools full outside the reserve. Each disk then reads a
// whole chunk's image for the other in its reserve while it takes in the other's image and copies it
// for its log, all from one reserve each: both recover, and both writes complete.
func TestTwoRecoveriesCrossingBetweenFullPoolsBothComplete(t *testing.T) {
	t.Parallel()
	pgA, pgB := pg0, core.PGID{Pool: testPool, Index: 1}
	tbl := rtable(4, 1)
	_, e := tbl.entry(pgA)
	e.Members = []Member{{Disk: 2}, {Disk: 1, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	_, e = tbl.entry(pgB)
	e.Members = []Member{{Disk: 1}, {Disk: 2, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 32<<20, RecoveryReserve(testConfig())
	c := newRClusterOn(t, tbl, sim.New(1, set))
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	x, y := chunkIn(pgA, 4, 0), chunkIn(pgB, 4, 0)
	c.writeWhole(pgA, x, 0, core.BlocksPerChunk, 1)
	c.writeWhole(pgB, y, 0, core.BlocksPerChunk, 2)
	c.reps[0].plant.noRecovery, c.reps[1].plant.noRecovery = true, true
	c.publish(c.next(func(t *Table) {
		for _, pg := range []core.PGID{pgA, pgB} {
			setInterval(t, pg, 2)
		}
		_, e := t.entry(pgA)
		e.Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
		_, e = t.entry(pgB)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	data := [2][]byte{bytes.Repeat([]byte{8}, core.BlockSize), bytes.Repeat([]byte{9}, core.BlockSize)}
	ws := [2]core.RequestID{c.write(pgA, x, 0, data[0]), c.write(pgB, y, 0, data[1])}
	c.runFor(RetryAfter / 4)
	held := [2][]core.IOBuf{c.fillPool(0), c.fillPool(1)}
	c.reps[0].plant.noRecovery, c.reps[1].plant.noRecovery = false, false
	c.runFor(2 * RetryAfter)
	c.settle()
	for _, d := range []int{0, 1} {
		c.blockIs(d, x, 1, 1)
		c.blockIs(d, y, 1, 2)
		for _, ch := range []core.ChunkID{x, y} {
			if l := c.listed(d, ch); l.ListedIn != 0 {
				t.Fatalf("disk %d holds %+v", d+1, l)
			}
		}
	}
	for i, pg := range []core.PGID{pgA, pgB} {
		ch := []core.ChunkID{x, y}[i]
		if rp := c.reply(ws[i]); rp.Status == StatusRefused {
			pool := c.s.Node(uint32(i)).Pool()
			for _, b := range held[i] {
				pool.Free(b)
			}
			held[i] = nil
			c.resend(ws[i], pg, ch, 0, data[i])
			c.until(ws[i])
		}
		if rp := c.reply(ws[i]); rp.Status != StatusOK {
			t.Fatalf("the write held at disk %d answered %+v", i+1, rp)
		}
		for _, d := range []int{0, 1} {
			c.blockIs(d, ch, 0, data[i][0])
		}
	}
}

// A primary lacking maxRecoveries whole chunks whose only copy is on one member, a client write
// held on each and its pool full outside the reserve, as those writes leave it, must take in their
// images: the source reads them at once, only the first in its reserve, the rest in its ordinary
// room, which it has plenty of. Each image goes as a recovery's wherever it lies, so the primary
// takes it into its reserve; one sent as an ordinary message, as when the image's place decided,
// found no room there, and the recoveries and the writes they hold waited seconds past their retries.
// The four images and their log copies overfill the reserve: what it refuses waits a retry.
func TestRecoveriesIntoAPrimaryLackingAllTheirChunksComplete(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	_, e := tbl.entry(pg0)
	e.Members = []Member{{Disk: 1}, {Disk: 2, Mark: MarkDown}, {Disk: 3, Mark: MarkDown}}
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 32<<20, RecoveryReserve(testConfig())
	c := newRClusterOn(t, tbl, sim.New(1, set))
	plantAll(c, func(p *replicaPlants) { p.writeOnLister = true })
	var chs []core.ChunkID
	for i := range maxRecoveries {
		ch := chunkIn(pg0, 4, uint32(i))
		chs = append(chs, ch)
		c.writeWhole(pg0, ch, 0, core.BlocksPerChunk, byte(i+1))
	}
	c.reps[1].plant.noRecovery = true
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 2)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 2}, {Disk: 1}, {Disk: 3}}
	}), true)
	data := bytes.Repeat([]byte{0x77}, core.BlockSize)
	var ws []core.RequestID
	for _, ch := range chs {
		ws = append(ws, c.write(pg0, ch, 0, data))
	}
	c.runFor(RetryAfter / 4)
	pool, filler := c.s.Node(1).Pool(), c.fillPool(1)
	c.reps[1].plant.noRecovery = false
	c.runFor(4 * RetryAfter)
	c.settle()
	for i, ch := range chs {
		for _, d := range []int{1, 2} {
			c.blockIs(d, ch, 1, byte(i+1))
		}
	}
	for _, b := range filler {
		pool.Free(b)
	}
	for i, w := range ws {
		if rp := c.reply(w); rp.Status != StatusOK {
			c.resend(w, pg0, chs[i], 0, data)
			c.until(w)
		}
		if rp := c.reply(w); rp.Status != StatusOK {
			t.Fatalf("the write held on chunk %d answered %+v", i, rp)
		}
	}
}
