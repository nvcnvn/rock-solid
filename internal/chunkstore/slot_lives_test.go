package chunkstore

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// slotLife plays a random life of a disk with chunk slots: writes whole and in part as a primary or a member, commits, decisions that drop,
// some of an interval that never activates, refills, repairs, give-ups, drops in memory, checkpoints and restarts, some with nothing decided between
// them, while whole writes of another pool take what slots are free and a third pool's undecided write now and then holds the replay floor. After
// each restart every block a map or a held write names must hold what its version wrote there: a slot given away too early shows as another
// chunk's bytes. A life ends when the disk has no room for a write. It returns how many times a slot went to another chunk.
func slotLife(t *testing.T, seed uint64) (reused int) {
	r := rand.New(rand.NewPCG(sim.Salted(seed), 77))
	geo := disklog.Geometry{SegmentBlocks: core.BlocksPerChunk, SegmentCount: 64}
	if r.IntN(3) == 0 {
		geo = disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 24}
	}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = []uint64{1 << 40, 64 * core.BlockSize, 512 * core.BlockSize}[r.IntN(3)]
	h := newHarnessWithPool(t, cfg, geo, sim.NewPool(192<<20, 0), sim.DefaultDiskSettings())
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invRebuild, invUsage, invPools, invNoSpace} {
		h.inv.Off(i)
	}
	h.bytes = nil
	type img [core.BlocksPerChunk]byte
	content := map[core.ChunkID]map[uint64]*img{}
	cs := []core.ChunkID{chunk(2), chunk(3), chunk(4), chunk(5)}
	for _, c := range cs {
		content[c] = map[uint64]*img{0: {}}
	}
	unactivated := false // the last decision is persisted and its interval not active
	write := func(p core.PoolID, c core.ChunkID, n int, v uint64, gate bool, b byte) Reply {
		id := h.id()
		h.changed = true
		data := fill(n*core.BlockSize, b)
		rq := Request{Pool: p, ID: id, Chunk: c, Len: uint32(len(data)), Buf: h.writeBuf(0, data)}
		if gate {
			rq.Gated, rq.Interval = true, 2
		} else {
			rq.Version = v
		}
		h.s.Write(&h.ctx, rq, &h.out)
		h.take()
		h.settle()
		if gate {
			return Reply{}
		}
		return h.reply(id)
	}
	full := false     // a write or decision found no segment free, which ends the life
	var held []uint64 // the primary's writes
	room := func(id uint64) {
		h.settle()
		if full = full || errors.Is(h.reply(id).Err, disklog.ErrNoSpace); !full {
			h.ok(id)
		}
	}
	otherIv := uint32(1)
	decideOther := func() {
		otherIv++
		id := h.id()
		h.s.Persist(&h.ctx, id, testPool+1, 0, 1, otherIv, nil, nil, &h.out)
		h.take()
		room(id)
	}
	decideOther()
	log, iv, num, fillB, gated := "", uint32(2), uint32(0), byte(0), true
	listed, left := map[core.ChunkID]uint64{}, map[core.ChunkID]bool{}
	h.sync(h.persist(0, 1, iv, nil))
	slotsSeen := map[core.LBA]core.ChunkID{}
	sweep := func(when string) {
		check := func(c core.ChunkID, e Extent) {
			if e.LBA == 0 || content[c] == nil {
				return
			}
			im := content[c][e.Version]
			if im == nil && when == "a full disk" {
				return // the part on the disk of the write that found no room
			}
			for b := int(e.First); b < e.end(); b += 1 + int(e.Count)/3 {
				if got := h.disk.Read(e.BlockLBA(uint16(b)), 1)[0]; im == nil || got != im[b] {
					t.Fatalf("seed %d, %s: chunk %d block %d of %#x at %d holds %d, not %v\n%s", seed, when, c.Index, b, e.Version, e.BlockLBA(uint16(b)), got, im != nil, log)
				}
			}
		}
		for _, c := range cs {
			vers := append(h.s.ix.frozen(nil, testPool, c), 0, 0)
			for i := 0; i < len(vers); i += 2 {
				if vers[i] == 0 && i+2 < len(vers) {
					continue
				}
				for _, e := range h.s.ix.Extents(nil, testPool, c, vers[i]) {
					check(c, e)
				}
			}
		}
		for i := range h.s.ops {
			if o := &h.s.ops[i]; o.kind != 0 && o.req.Gated && !o.dropped {
				for j := range o.items {
					it := &o.items[j]
					e := Extent{First: it.entry.First, Count: it.entry.Count, Version: it.entry.Version, Header: it.lba}
					switch it.entry.Kind {
					case disklog.EntryWrite:
						e.LBA = it.lba + core.LBA(it.headerBlocks) + core.LBA(it.payload/core.BlockSize)
					case disklog.EntrySlot:
						e.LBA = h.s.ix.slotLBA(&it.entry)
					default:
						continue
					}
					check(it.entry.Chunk, e)
				}
			}
		}
	}
	decide := func() {
		iv++
		num, gated = 0, r.IntN(2) == 0
		peers, _ := h.peerState(0, 1)
		var missing []ChunkVersion
		clear(listed)
		keep := map[core.ChunkID]uint64{}
		for _, p := range peers {
			if !slices.Contains(cs, p.Chunk) {
				continue
			}
			k := p.Whole
			if r.IntN(3) == 0 { // others hold an older version alone, or a newer one
				vs := []uint64{}
				for v := range content[p.Chunk] {
					if v != 0 && v <= p.Logged && v+8 > p.Whole {
						vs = append(vs, v)
					}
				}
				slices.Sort(vs)
				if len(vs) > 0 {
					k = vs[r.IntN(len(vs))]
				}
			}
			if k == 0 {
				continue
			}
			keep[p.Chunk] = k
			if k != p.Whole || p.Logged != k || p.Listed {
				missing = append(missing, ChunkVersion{Chunk: p.Chunk, Version: k})
				listed[p.Chunk] = k
			}
		}
		if room(h.persist(0, 1, iv, missing)); full {
			return
		}
		if unactivated = r.IntN(4) == 0; unactivated {
			log += fmt.Sprintf(" unactivated%d%v", iv, missing)
			for _, c := range cs {
				left[c] = false
			}
			return
		}
		for _, c := range cs {
			h.settleChunk(c, keep[c])
			left[c] = false
		}
		log += fmt.Sprintf(" decide%d%v", iv, missing)
	}
	grabs := uint32(0)
	grab := func() { // another chunk's whole writes take what slots are free
		for range 2 + r.IntN(8) {
			grabs++
			if write(testPool+2, chunk(6), core.BlocksPerChunk, MakeVersion(9, grabs), false, 251).Err != nil {
				break
			}
			e, _ := h.s.ix.Lookup(testPool+2, chunk(6), 0)
			if s, in := h.s.ix.slotOf(e); in {
				if was, ok := slotsSeen[s]; ok && was != chunk(6) {
					reused++
				}
				slotsSeen[s] = chunk(6)
			}
		}
	}
	checkpoint := func() {
		h.s.beginCheckpoint(&h.ctx, true, &h.out)
		h.take()
		for range r.IntN(60) {
			room(h.write(chunk(1), uint32(r.IntN(16))*4*core.BlockSize, fill(16*core.BlockSize, 1), 0))
		}
		log += " checkpoint"
	}
	newest := func(c core.ChunkID) uint64 { return h.s.Newest(testPool, c) }
	for range 14 + r.IntN(20) {
		c := cs[r.IntN(len(cs))]
		if r.IntN(2) == 0 {
			c = cs[0]
		}
		if unactivated && r.IntN(3) == 0 {
			decide()
		}
		switch k := r.IntN(24); {
		case k == 20 && !unactivated:
			write(testPool+1, chunk(9), 1, 0, true, 7)
			log += " other"
		case k == 21:
			decideOther()
			if _, err := h.s.Settle(&h.ctx, testPool+1, chunk(9), h.s.Newest(testPool+1, chunk(9)), &h.out); err != nil {
				t.Fatal(err)
			}
			h.take()
			h.settle()
			log += " other decided"
		case k >= 22:
			grab()
			log += " grab"
		case k < 9 && listed[c] == 0 && !left[c] && !unactivated:
			first, n := 0, core.BlocksPerChunk
			if r.IntN(2) == 0 {
				cut := []int{1, 100, 1000, core.BlocksPerChunk - 1}[r.IntN(4)]
				if r.IntN(2) == 0 {
					n = cut
				} else {
					first, n = cut, n-cut
				}
			}
			fillB = fillB%250 + 1
			base := newest(c)
			im := *content[c][base]
			for b := first; b < first+n; b++ {
				im[b] = fillB
			}
			if gated {
				var epoch uint64
				if r.IntN(6) == 0 {
					epoch = uint64(iv)
				}
				held = append(held, h.gatedAt(c, uint32(first)*core.BlockSize, fill(n*core.BlockSize, fillB), iv, epoch))
				h.settle()
				// One that failed behind an undecided write of its chunk is answered only after it.
				full = slices.ContainsFunc(held, func(id uint64) bool { return errors.Is(h.replies[id].Err, disklog.ErrNoSpace) }) ||
					slices.ContainsFunc(h.s.ops, func(o op) bool { return o.kind != 0 && errors.Is(o.err, disklog.ErrNoSpace) })
			} else {
				if base>>32 == uint64(iv) {
					num = max(num, uint32(base))
				}
				num++
				content[c][MakeVersion(iv, num)] = &im
				room(h.memberWrite(c, uint16(first), uint16(n), MakeVersion(iv, num), fillB))
			}
			v := newest(c)
			if v != base {
				content[c][v] = &im
			} else if !full {
				t.Fatalf("seed %d: the disk took no write of chunk %d\n%s", seed, c.Index, log)
			}
			log += fmt.Sprintf(" w%d@%x[%d+%d)", c.Index, v, first, n)
		case k < 11 && gated && !unactivated:
			for _, it := range h.s.Unsettled(nil) {
				if it.Chunk == c {
					o := &h.s.ops[h.s.chunks[h.s.chunkOf[it]].pending[0]]
					log += fmt.Sprintf(" commit%d@%x", c.Index, o.version)
					h.s.Commit(&h.ctx, testPool, c, o.req.ID, &h.out)
					h.take()
					h.settle()
				}
			}
		case k == 11 || k == 12:
			decide()
		case k == 13 && listed[c] != 0 && !unactivated:
			data, v := map[uint16]byte{}, listed[c]
			var holes []uint16
			for b, x := range content[c][v] {
				if x != 0 {
					data[uint16(b)] = x
				} else {
					holes = append(holes, uint16(b))
				}
			}
			id := h.recoverWrite(Request{Pool: testPool, Chunk: c, Interval: iv, HasVer: true, Ver: v, Buf: recoveryBuf(h, data, holes...)})
			h.settle()
			if h.reply(id).Err == nil {
				delete(listed, c)
			}
			log += fmt.Sprintf(" refill%d@%x:%v", c.Index, v, h.reply(id).Err)
		case k == 14 || k == 15:
			for _, e := range h.s.ix.Extents(nil, testPool, c, 0) {
				if _, in := h.s.ix.slotOf(e); in && e.LBA != 0 && e.Count <= 30 {
					for b := int(e.First); b < e.end(); b++ {
						h.supplyGood(BaseFetch{Pool: testPool, Chunk: c, Block: uint16(b), Version: e.Version, LBA: e.BlockLBA(uint16(b))}, fill(core.BlockSize, content[c][e.Version][b]))
					}
					log += fmt.Sprintf(" repair%d[%d+%d)", c.Index, e.First, e.Count)
				}
			}
		case k == 16:
			if listed[c] == 0 && h.s.DropLeft(&h.ctx, testPool, c, &h.out) == nil {
				left[c] = true
				h.take()
				h.settle()
				log += fmt.Sprintf(" dropleft%d", c.Index)
			}
		case k == 17 && r.IntN(2) == 0 && !unactivated:
			id := h.id()
			h.changed = true
			h.s.Revert(&h.ctx, id, testPool, c, iv, &h.out)
			h.take()
			h.settle()
			delete(listed, c)
			log += fmt.Sprintf(" giveup%d:%v", c.Index, h.reply(id).Err)
			decide()
		case k == 18 && !h.s.checkpointing:
			checkpoint()
		case k == 19:
			if r.IntN(4) > 0 {
				grab()
			}
			restart(h)
			log += " restart"
			sweep("restart")
			for r.IntN(2) == 0 {
				grab()
				if r.IntN(2) == 0 && !h.s.checkpointing {
					checkpoint()
				}
				restart(h)
				log += " again"
				sweep("restart again")
			}
			decide()
			sweep("decision")
		}
		for _, lba := range h.slotsInUse() {
			for _, c := range cs {
				if e, ok := h.s.ix.Lookup(testPool, c, 0); ok {
					if s, in := h.s.ix.slotOf(e); in && s == lba {
						if was, ok := slotsSeen[lba]; ok && was != c {
							reused++
						}
						slotsSeen[lba] = c
					}
				}
			}
		}
		if h.s.Err() != nil {
			t.Fatalf("seed %d: %v: %s", seed, h.s.Err(), log)
		}
		if full {
			restart(h)
			sweep("a full disk")
			return reused
		}
	}
	grab()
	sweep("the end")
	restart(h)
	sweep("last restart")
	unactivated = false
	if decide(); full {
		return reused
	}
	sweep("last decision")
	h.checkSlots()
	return reused
}

func TestASlotIsNeverGivenAwayWhileARestartNamesIt(t *testing.T) {
	t.Parallel()
	reused := 0
	seeds.Run(t, 40, 80, func(seed uint64) { reused += slotLife(t, seed) })
	if seeds.Default() {
		// The first in which one decision keeps a held write and the next drops it, and the first in which a repair empties a slot under a write
		// that a decision then drops.
		reused += slotLife(t, 255) + slotLife(t, 360)
		if reused == 0 {
			t.Error("no slot went to another chunk, so nothing was checked")
		}
	}
}
