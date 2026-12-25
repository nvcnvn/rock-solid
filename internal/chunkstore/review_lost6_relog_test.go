package chunkstore

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// relogLoss plays random undecided writes of one chunk in interval 2, some of whose entries the store logs again, with records of
// the chunk that rot and restarts between, checkpoints stalled or not. What the disk then reports whole must be whole once decided.
func relogLoss(t *testing.T, seed uint64) (proven int, bad string) {
	r := rand.New(rand.NewPCG(seed, 541))
	x := newRelogRun(t)
	for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
		x.inv.Off(i)
	}
	const blocks = 200
	type image [blocks]byte
	content, log, fillByte := map[uint64]image{}, "", byte(0)
	pending := func() []*op {
		ci, ok := x.s.chunkOf[PoolChunk{testPool, x.z}]
		if !ok {
			return nil
		}
		var os []*op
		for _, oi := range x.s.chunks[ci].pending {
			os = append(os, &x.s.ops[oi])
		}
		return os
	}
	if r.IntN(2) == 0 {
		x.replayFrom()
	}
	writes := func() {
		for range 1 + r.IntN(3) {
			top := x.s.Newest(testPool, x.z)
			im := content[top]
			first := r.IntN(blocks - 8)
			n := 1 + r.IntN(8)
			if r.IntN(2) == 0 {
				first, n = 0, 1+r.IntN(blocks)
			}
			if fillByte++; fillByte == 0 {
				fillByte = 1
			}
			for range r.IntN(3) {
				x.other() // shares its round
			}
			x.put(uint16(first), uint16(n), fillByte)
			for b := first; b < first+n; b++ {
				im[b] = fillByte
			}
			v := x.s.Newest(testPool, x.z)
			content[v] = im
			log += fmt.Sprintf(" write %x [%d,%d)", v, first, first+n)
		}
	}
	writes()
	for range 1 + r.IntN(3) {
		if os := pending(); len(os) > 0 && r.IntN(4) > 0 {
			o := os[r.IntN(len(os))]
			if it := o.items[r.IntN(len(o.items))]; it.state == itemDurable {
				x.disk.FlipBit(it.lba, 60, 1)
				log += fmt.Sprintf(" LOSE lsn %d (%v first %d of %x)", it.lsn, it.entry.Kind, it.entry.First, it.entry.Version)
			}
		}
		if e, ok := x.s.Index().Lookup(testPool, chunk(1), uint16(r.IntN(64))); ok && e.Header != 0 && r.IntN(2) == 0 {
			x.disk.FlipBit(e.Header, 60, 1)
			log += " LOSE another chunk's"
		}
		if r.IntN(3) == 0 {
			x.s.checkpointing = true
			log += " no checkpoint"
		}
		for range r.IntN(5) * 130 {
			x.other()
			x.settle()
		}
		restart(x.harness)
		log += " restart"
		if x.s.Err() != nil {
			return 0, ""
		}
	}
	got, _ := x.peerState(0, 1)
	for _, p := range got {
		if p.Chunk != x.z || p.Whole == 0 {
			continue
		}
		if x.s.LostLSN() != 0 {
			proven++
		}
		want := content[p.Whole]
		x.decide()
		for b := range want {
			var has byte
			if e, ok := x.s.Index().Lookup(testPool, x.z, uint16(b)); ok && e.LBA != 0 {
				has = x.disk.Read(e.LBA+core.LBA(uint16(b)-e.First), 1)[0]
			}
			if has != want[b] {
				return proven, fmt.Sprintf("seed %d: reported whole at %x, block %d holds %d, want %d:%s", seed, p.Whole, b, has, want[b], log)
			}
		}
	}
	return proven, ""
}

func TestReviewWhatIsWholeAfterEntriesLoggedAgainIsWhole(t *testing.T) {
	proven, bad := 0, 0
	seeds.Run(t, 0, 100, func(seed uint64) {
		n, b := relogLoss(t, seed)
		if proven += n; b != "" {
			bad++
			t.Error(b)
		}
	})
	t.Logf("%d reported whole past a lost record, %d of them wrong", proven, bad)
}

// Which writes a disk can still prove whole when a record of another chunk before them is lost, by their size.
func TestReviewWhichSizesOfWriteAreProven(t *testing.T) {
	for _, cfg := range []string{"default", "relog"} {
		var out string
		for _, n := range []uint32{1, 16, 32, 64, 128, 192, 240, 250, 252, 253, 254, 255, 256, 512, core.BlocksPerChunk} {
			c := testConfig()
			geo := disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 64}
			if cfg == "relog" {
				c, geo = relogConfig(8), relogGeometry
				if n > 256 {
					continue
				}
			} else {
				d := disklog.DefaultConfig()
				c.Log.MaxRecordBytes, c.Log.MaxReplayBytes = d.MaxRecordBytes, d.MaxReplayBytes
			}
			h := newHarnessOn(t, c, geo)
			h.s.SetSessions(SessionTable{Next: 1})
			for _, i := range []string{invReplay, invReads, invAcked, invMove, invUsage, invPools} {
				h.inv.Off(i)
			}
			a, b := chunk(1), chunk(2)
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(a, 0, 1, MakeVersion(3, 1), 1))
			x, _ := h.s.Index().Lookup(testPool, a, 0)
			h.sync(h.numbered(b, 0, uint16(n), MakeVersion(3, 1), 2))
			h.sync(h.numbered(chunk(3), 0, 1, MakeVersion(3, 1), 3))
			h.disk.FlipBit(x.Header, 60, 1)
			restart(h)
			got, _ := h.peerState(0, 1)
			for _, p := range got {
				if p.Chunk == b {
					out += fmt.Sprintf(" %d:%v", n, p.Whole != 0)
				}
			}
			if h.s.LostLSN() == 0 {
				t.Error("no record lost")
			}
		}
		t.Logf("%s settings, blocks written and whether proven whole:%s", cfg, out)
	}
}
