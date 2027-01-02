package chunkstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// refillSeen counts what runs of refillLife came to.
type refillSeen struct{ torn, ended, givenUp, lost, refused, unopened int }

// refilled is a chunk of refillLife: the version the disk holds whole, 0 for none, the one it is listed for, 0 when it is not, and the byte its
// first, middle and last block hold.
type refilled struct {
	c           core.ChunkID
	whole, want uint64
	holds       [3]byte
	// end is the header of the record with the end of its last refill, 0 for none.
	end core.LBA
}

// tag is the byte a block of r's chunk written at version v holds.
func (r *refilled) tag(v uint64) byte { return byte(r.c.Index)<<4 | byte(v%15+1) }

func (r *refilled) at(v uint64) { r.whole, r.holds = v, [3]byte{r.tag(v), r.tag(v), r.tag(v)} }

// refillLife has one member's store take writes, decisions that list chunks, refills that end or are cut off, give-ups, cleaning and checkpoints
// at random, on a disk with chunk slots for some seeds. An undecided write of another PG holds the replay point back for a while, so a restart
// replays records its checkpoint's index is newer than. The disk holds each chunk whole at the version the model says, in that version's bytes. In
// half the seeds restarts also find a record lost to a bad sector, one in two with a refill's end: then a block may fail its read or be of another
// version, never of another chunk.
func refillLife(t *testing.T, seed uint64, plant plants, seen *refillSeen) error {
	rng := core.NewRand(seed ^ 0x4ef111)
	pick := func(n int) int { return int(rng.Below(uint64(n))) }
	lossy, slots := seed%2 == 1, seed%8 >= 6
	cfg, geo, blocks, steps := cleanConfig(), disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}, uint16(40), 60
	cfg.Log.MaxRecordBytes, cfg.Log.MaxReplayBytes = 16*core.BlockSize, 512*core.BlockSize
	if slots {
		cfg, geo, blocks, steps = testConfig(), slotGeometry, core.BlocksPerChunk, 20
	}
	pool := sim.NewPool(256<<20, 0) // A crash leaves the buffers of what it cut off in use.
	h := newHarnessWithPool(t, cfg, geo, pool, sim.DefaultDiskSettings())
	h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
	h.plant, h.s.plant = plant, plant
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove, invNoSpace} {
		h.inv.Off(i)
	}
	h.s.SetSessions(SessionTable{Next: 1})
	interval, version := uint32(2), uint32(0)
	next := func() uint64 { version++; return MakeVersion(interval, version) }
	const pg = 0
	inPG := func(c core.ChunkID) bool { return core.PGIndexOf(c.Hash(), 2) == pg }
	chunks := make([]refilled, 5)
	for i, n := 0, uint32(1); i < len(chunks); n++ {
		if c := chunk(n); inPG(c) {
			chunks[i].c, i = c, i+1
		}
	}
	settle := func(c core.ChunkID) {
		if _, err := h.s.Settle(&h.ctx, testPool, c, h.s.Settled(testPool, c), &h.out); err != nil {
			t.Fatalf("seed %d: interval %d: %v", seed, interval, err)
		}
		h.take()
	}
	h.sync(h.persist(pg, 2, interval, nil))
	other, otherIn := chunk(60), uint32(1)
	// otherDecides settles the other PG's write and has it take a new one.
	otherDecides := func() {
		otherIn++
		h.sync(h.persist(1-pg, 2, otherIn, nil))
		settle(other)
		h.settle()
		for other.Inode++; inPG(other); other.Inode++ {
		}
		h.gated(other, 0, fill(core.BlockSize, 0xf1), otherIn)
		h.settle()
	}
	for inPG(other) {
		other.Inode++
	}
	otherDecides()
	decide := func(list bool) {
		var l []ChunkVersion
		for i := range chunks {
			r := &chunks[i]
			if list && pick(2) == 0 {
				r.want = next()
			}
			if r.want != 0 {
				l = append(l, ChunkVersion{Chunk: r.c, Version: r.want})
			}
		}
		slices.SortFunc(l, func(a, b ChunkVersion) int { return compareChunk(a.Chunk, b.Chunk) })
		interval++
		version = 0
		h.sync(h.persist(pg, 2, interval, l))
		for i := range chunks {
			settle(chunks[i].c)
		}
		h.settle()
	}
	lost, damaged := false, map[uint64]bool{}
	// start restarts the store and reports whether it opened: #738 has a disk with slots refused over a header this run rotted.
	start := func() bool {
		h.crashIf = nil
		h.disk.Crash(func(int, core.LBA) bool { return false })
		if !h.reopen(disklog.ModeOpen) {
			var c *disklog.CorruptError
			if !slots || !errors.As(h.s.Err(), &c) || !damaged[c.LSN] {
				t.Fatalf("seed %d: recovery stopped: %v", seed, h.s.Err())
			}
			seen.unopened++
			return false
		}
		h.s.SetSessions(SessionTable{Next: 1})
		return true
	}
	boot := func() bool {
		if r := &chunks[pick(len(chunks))]; lossy && pick(3) == 0 {
			at := r.end
			if e, _ := h.s.ix.Lookup(testPool, r.c, uint16(pick(2))*(blocks-1)); at == 0 || pick(2) == 0 {
				at = e.Header
			}
			if at != 0 {
				damaged[binary.LittleEndian.Uint64(h.disk.Read(at, 1)[32:])] = true // The header's LSN.
				loseHeader(h.disk, at, sim.DamageRead)
				lost = true
				seen.lost++
			}
		}
		if !start() {
			return false
		}
		decide(false)
		return true
	}
	check := func(what string) error {
		for i := range chunks {
			r := &chunks[i]
			ch, _ := h.s.ix.Chunk(testPool, r.c)
			if !lost && (ch.Whole != r.whole || ch.Version != r.whole || ch.Listed != r.want) {
				return fmt.Errorf("seed %d: %s: the disk holds %+v of chunk %d, want %#x whole, listed for %#x", seed, what, ch, r.c.Index, r.whole, r.want)
			}
			for k, b := range []uint16{0, blocks / 2, blocks - 1} {
				if r.want != 0 { // No read is served of a listed chunk.
					if e, _ := h.s.ix.Lookup(testPool, r.c, b); !lost && ((e.LBA != 0) != (r.whole != 0) || e.LBA != 0 && h.disk.Read(e.BlockLBA(b), 1)[0] != r.holds[k]) {
						return fmt.Errorf("seed %d: %s: block %d of chunk %d, listed for %#x, lies at %+v, which does not hold %#x", seed, what, b, r.c.Index, r.want, e, r.holds[k])
					}
					continue
				}
				id := h.read(r.c, uint32(b)*core.BlockSize, core.BlockSize)
				h.settle()
				rp := h.reply(id)
				if rp.Err != nil {
					if !lost {
						return fmt.Errorf("seed %d: %s: a read of block %d of chunk %d: %w", seed, what, b, r.c.Index, rp.Err)
					}
					continue
				}
				got := h.pool.Bytes(rp.Buf)[0]
				h.pool.Free(rp.Buf)
				if !lost && got != r.holds[k] || got != 0 && got>>4 != byte(r.c.Index) {
					return fmt.Errorf("seed %d: %s: block %d of chunk %d, whole at %#x, reads %#x, want %#x; the index holds %+v", seed, what, b, r.c.Index, r.whole, got, r.holds[k], ch)
				}
			}
		}
		return nil
	}
	for step := range steps {
		r := &chunks[pick(len(chunks))]
		if pick(8) == 0 {
			otherDecides()
		}
		what := ""
		switch k := pick(12); {
		case k < 3 && r.want == 0:
			v, n := next(), blocks
			if r.whole != 0 && pick(2) == 0 {
				n = 1
			}
			what = fmt.Sprintf("step %d, a write of %d blocks of chunk %d at %#x", step, n, r.c.Index, v)
			id := h.memberWrite(r.c, 0, n, v, r.tag(v))
			h.settle()
			if h.reply(id).Err != nil {
				return nil
			}
			if n == blocks {
				r.at(v)
			} else {
				r.whole, r.holds[0] = v, r.tag(v)
			}
		case k < 7 && r.want != 0:
			data := map[uint16]byte{}
			for b := range blocks {
				data[b] = r.tag(r.want)
			}
			cut := -1
			if pick(2) == 0 {
				cut = pick(14)
			}
			what = fmt.Sprintf("step %d, a refill of chunk %d at %#x cut at %d", step, r.c.Index, r.want, cut)
			var id uint64
			r.end = endOfRefill(h, func() {
				id = h.recoverWrite(Request{Pool: testPool, Chunk: r.c, HasVer: true, Ver: r.want, Version: r.want, Interval: interval, Buf: recoveryBuf(h, data)})
				for n := 0; n != cut && h.step(); n++ {
				}
			})
			rp, done := h.replies[id]
			switch {
			case done && rp.Err == nil:
				r.at(r.want)
				r.want = 0
				seen.ended++
			case done:
				seen.refused++
				if !boot() {
					return nil
				}
			default:
				seen.torn++
				was := r.want
				if !start() {
					return nil
				}
				if ch, _ := h.s.ix.Chunk(testPool, r.c); ch.Recovered == was { // The crash came past the refill's end, before its answer.
					r.at(was)
					r.want = 0
				}
				decide(false)
			}
		case k == 7:
			what = fmt.Sprintf("step %d, a decision", step)
			decide(true)
		case k == 8 && r.want != 0:
			what = fmt.Sprintf("step %d, a give-up of chunk %d at %#x", step, r.c.Index, r.want)
			id := h.id()
			h.s.Revert(&h.ctx, id, testPool, r.c, interval, &h.out)
			h.take()
			h.sync(id)
			r.want = 0
			seen.givenUp++
			if ch, _ := h.s.ix.Chunk(testPool, r.c); lost {
				r.whole = ch.Whole
			}
			decide(false)
		case k >= 10:
			what = fmt.Sprintf("step %d, a restart", step)
			if !boot() {
				return nil
			}
		default:
			what = fmt.Sprintf("step %d, a checkpoint and cleaning", step)
			if !h.s.checkpointing {
				h.s.beginCheckpoint(&h.ctx, true, &h.out)
			}
			h.take()
			h.settle()
			h.clean(int(h.s.sb.SegmentCount) / 2)
		}
		if err := check(what); err != nil {
			return err
		}
	}
	h.checkSlots()
	return nil
}

func TestARefillIsWholeOrNotThereAndNoChunkReadsAsAnother(t *testing.T) {
	t.Parallel()
	var seen refillSeen
	seeds.Run(t, 0, 48, func(seed uint64) {
		if err := refillLife(t, seed, plants{}, &seen); err != nil {
			t.Error(err)
		}
	})
	if seeds.Default() && (seen.torn == 0 || seen.ended == 0 || seen.givenUp == 0 || seen.lost == 0) {
		t.Errorf("the runs came to %+v: something was never tried", seen)
	}
	t.Logf("%+v", seen)
}
