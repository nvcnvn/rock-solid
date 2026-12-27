package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// gatedRun is a primary's store that orders gated writes of a few chunks, each in a PG of its own, commits them late,
// checkpoints, persists decisions and crashes, in an order its seed draws, beside other chunks' writes that age the held
// ones past the replay window; and, for each chunk, what its writes left.
type gatedRun struct {
	*harness
	rng     *core.Rand
	request uint64
	chunks  []gatedChunk
}

type gatedChunk struct {
	id           core.ChunkID
	pg, interval uint32
	newest       uint64
	blocks       [gatedBlocks]byte
	// asked is the version each request took; open, the writes not committed yet, in order.
	asked map[uint64]uint64
	open  []uint64
	// listed says the disk lacks version kept until its recovery write.
	listed bool
	kept   uint64
	// wait says the PG waits for a decision since a restart, before which it takes no write.
	wait bool
}

const (
	gatedBlocks = 40
	gatedPGs    = 4
)

func newGatedRun(t *testing.T, seed uint64) *gatedRun {
	cfg := relogConfig(2)
	cfg.Log.MaxRecordBytes = 8 * core.BlockSize
	r := &gatedRun{harness: newHarnessOn(t, cfg, relogGeometry), rng: core.NewRand(sim.Salted(seed))}
	for _, inv := range []string{invReads, invReplay, invMove} {
		r.inv.Off(inv)
	}
	for i, pg := uint32(10), uint32(0); pg < 3; i++ {
		if c := chunk(i); core.PGIndexOf(c.Hash(), gatedPGs) == pg {
			r.chunks = append(r.chunks, gatedChunk{id: c, pg: pg, interval: 1, asked: map[uint64]uint64{}})
			pg++
		}
	}
	for i := range r.chunks {
		r.decide(&r.chunks[i])
	}
	return r
}

// put orders a gated write of a few blocks of c, more than one record holds in one of four.
func (r *gatedRun) put(c *gatedChunk) {
	n := 1 + r.rng.Below(3)
	if r.rng.Chance(1, 4) {
		n = uint64(r.s.maxWrite) + 1 + r.rng.Below(3)
	}
	first := r.rng.Below(gatedBlocks - n + 1)
	r.request++
	id := r.writeReq(c.id, uint32(first)*core.BlockSize, fill(int(n)*core.BlockSize, byte(r.request)),
		Request{Interval: c.interval, Gated: true, PGs: gatedPGs, Session: 1, Incarnation: 1, Request: r.request, Oldest: 1})
	r.settle()
	r.logged(id)
	for b := first; b < first+n; b++ {
		c.blocks[b] = byte(r.request)
	}
	c.newest = r.s.Newest(testPool, c.id)
	c.asked[r.request] = c.newest
	c.open = append(c.open, id)
}

// logged fails the run unless the disk logged gated write id: a write it refused leaves nothing for a restart to keep.
func (r *gatedRun) logged(id uint64) {
	r.t.Helper()
	if l, ok := r.durableAt[id]; !ok || l.Err != nil {
		r.t.Fatalf("a held write was answered %+v, logged %v", l, ok)
	}
}

// makeRoom has peering decide every PG once half a disk was written past the oldest held record. A recovery nothing
// commits keeps every record after it from being cleaned, and a disk that fills up so refuses the next write.
func (r *gatedRun) makeRoom() {
	if r.s.ReplayFloor().LagBytes > uint64(relogGeometry.SegmentCount)*uint64(relogGeometry.SegmentBlocks)*core.BlockSize/2 {
		for i := range r.chunks {
			r.decide(&r.chunks[i])
		}
	}
}

// refill orders the recovery write of listed chunk c, whose source holds all its writes.
func (r *gatedRun) refill(c *gatedChunk) {
	image := map[uint16]byte{}
	for b, v := range c.blocks {
		if v != 0 {
			image[uint16(b)] = v
		}
	}
	id := r.recoverWrite(Request{Pool: testPool, Chunk: c.id, Interval: c.interval, Gated: true, Ver: c.kept, Buf: recoveryBuf(r.harness, image)})
	r.settle()
	r.logged(id)
	c.open = append(c.open, id)
	c.listed = false
	for q, v := range c.asked {
		if intervalOf(v) < c.interval {
			delete(c.asked, q)
		}
	}
}

// decide persists the next interval's decision for c's PG, which keeps every write. It lists c while the disk lacks a
// version of it, and now and then for a write other members alone hold.
func (r *gatedRun) decide(c *gatedChunk) {
	var missing []ChunkVersion
	if !c.listed && c.interval > 1 && r.rng.Chance(1, 4) {
		c.newest, _ = intervalVersion(c.newest, c.interval)
		c.blocks[r.rng.Below(gatedBlocks)] = 0xff
		c.listed = true
	}
	if c.listed {
		c.kept = c.newest
		missing = append(missing, ChunkVersion{Chunk: c.id, Version: c.kept})
	}
	c.interval++
	c.wait = false
	r.sync(r.persist(c.pg, gatedPGs, c.interval, missing))
	r.settleChunk(c.id, r.s.Settled(testPool, c.id))
	c.open = c.open[:0]
	if c.listed {
		r.s.Cover(testPool, c.id, c.interval)
	}
}

// check compares the disk's copy of each chunk it lists nothing of with the chunk's writes.
func (r *gatedRun) check() {
	r.t.Helper()
	for i := range r.chunks {
		c := &r.chunks[i]
		if c.listed || c.wait || c.newest == 0 {
			continue
		}
		got := r.readNow(c.id, 0, gatedBlocks*core.BlockSize)
		for b, v := range c.blocks {
			if g := got[b*core.BlockSize:][:core.BlockSize]; !bytes.Equal(g, fill(core.BlockSize, v)) {
				r.t.Fatalf("block %d of %v reads %#x at version %x, its writes left %#x", b, c.id, g[0], c.newest, v)
			}
		}
		for q, v := range c.asked {
			if got, _ := r.s.Index().Resent(testPool, c.id, gatedPGs, 1, 1, q); got != v {
				r.t.Fatalf("request %d of %v, ordered as %x, sent again finds version %x: it would be applied twice", q, c.id, v, got)
			}
		}
	}
}

// crash restarts the store, half the time in the middle of a write it tears, and has peering decide some PGs. The store
// must report each chunk it lists nothing of whole at its newest write.
func (r *gatedRun) crash() {
	r.t.Helper()
	r.settle()
	c := &r.chunks[r.rng.Below(uint64(len(r.chunks)))]
	if r.rng.Chance(1, 2) && !c.listed && !c.wait {
		n := r.s.maxWrite + 1
		r.request++
		r.writeReq(c.id, 0, fill(int(n)*core.BlockSize, byte(r.request)),
			Request{Interval: c.interval, Gated: true, PGs: gatedPGs, Session: 1, Incarnation: 1, Request: r.request, Oldest: 1})
		for {
			pending := r.s.chunks[r.s.chunkOf[PoolChunk{testPool, c.id}]].pending
			items := r.s.ops[pending[len(pending)-1]].items
			if items[len(items)-1].state == itemDurable {
				for b := range n {
					c.blocks[b] = byte(r.request)
				}
				c.newest = r.s.Newest(testPool, c.id)
				c.asked[r.request] = c.newest
				r.settle()
				break
			}
			if items[0].state == itemDurable && items[1].state == itemDurable {
				r.queue = r.queue[:0]
				break
			}
			if !r.step() {
				r.t.Fatal("the write never became durable")
			}
		}
	}
	restart(r.harness)
	for i := range r.chunks {
		if c := &r.chunks[i]; !c.listed && r.s.Whole(testPool, c.id) != c.newest {
			r.t.Fatalf("after a restart the disk reports %v whole at %x, want %x", c.id, r.s.Whole(testPool, c.id), c.newest)
		}
	}
	// Peering decides some PGs now, the others whenever it is drawn.
	for i := range r.chunks {
		if r.rng.Chance(1, 2) {
			r.decide(&r.chunks[i])
		} else {
			r.chunks[i].wait = true
		}
	}
	r.check()
}

// act takes one drawn step.
func (r *gatedRun) act() {
	r.makeRoom()
	c := &r.chunks[r.rng.Below(uint64(len(r.chunks)))]
	k := r.rng.Below(12)
	if c.wait && k < 6 {
		k = 9
	}
	switch k {
	case 0, 1, 2:
		r.put(c)
	case 3, 4:
		if len(c.open) > 0 {
			r.s.Commit(&r.ctx, testPool, c.id, c.open[0], &r.out)
			r.take()
			r.settle()
			c.open = slices.Delete(c.open, 0, 1)
		}
	case 5:
		if c.listed {
			r.refill(c)
		}
	case 6:
		if r.settle(); !r.s.checkpointing {
			r.s.beginCheckpoint(&r.ctx, true, &r.out)
			r.take()
			r.settle()
		}
	case 7:
		if r.rng.Chance(1, 2) {
			r.decide(c)
		}
	case 8:
		if r.rng.Chance(1, 2) {
			r.crash()
		}
	default:
		for n := r.rng.Below(24); n > 0; n-- {
			r.write(chunk(1), uint32(n%16)*4*core.BlockSize, fill(4*core.BlockSize, byte(n)), 0)
			if r.rng.Chance(1, 2) {
				r.settle()
			}
		}
		for n := r.rng.Below(8); n > 0; n-- {
			r.step()
		}
	}
}

// [property] A store that crashes between the checkpoints, commits and decisions of its gated writes, or as it logs one,
// reports each chunk whole at its newest write, and once peering decides a PG serves every block of its chunk as the
// writes left it and knows each request by the version it took, whichever of the writes it had logged again and
// whichever other PGs still wait.
func TestRestartsKeepTheHeldWritesOfPGsDecidedApart(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 25, func(seed uint64) {
		r := newGatedRun(t, seed)
		for range 200 {
			r.act()
		}
		r.crash()
		for i := range r.chunks {
			r.decide(&r.chunks[i])
		}
		r.check()
	})
}
