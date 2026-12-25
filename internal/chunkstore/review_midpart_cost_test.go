package chunkstore

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// What one rotted record costs a busy disk: 48 chunks in 4 PGs take numbered writes, a few at a time sharing rounds, with checkpoints as they
// come due and one PG's writes left undecided for long, one record of a random chunk is lost, and the disk restarts. It logs how many chunks the disk
// doubts, how many of those miss nothing, and that a decision that lists them and their refills end every doubt.
func TestReviewMidpartDoubtsOnABusyDisk(t *testing.T) {
	t.Parallel()
	const chunks, pgs = 48, 4
	runs, doubted, sound, torn, unsaid, most, full := 0, 0, 0, 0, 0, 0, 0
	stale := 0        // doubts a start that finds no lost record still reports
	var passed [2]int // second starts that find no lost record
	var left [2]int   // with a checkpoint before the second restart, and without
	seeds.Run(t, 0, 40, func(seed uint64) {
		r := rand.New(rand.NewPCG(seed, 5514))
		x := newRelogRun(t)
		h := x.harness
		for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
			h.inv.Off(i)
		}
		for pg := range uint32(pgs) {
			h.sync(h.persist(pg, pgs, 3, nil))
		}
		top, writes := map[core.ChunkID]uint64{}, 100+r.IntN(300)
		for i := range writes {
			c := chunk(uint32(10 + r.IntN(chunks)))
			if top[c] == 0 {
				top[c] = MakeVersion(3, 0)
			}
			top[c]++
			first, n := uint16(r.IntN(180)), uint16(1+r.IntN(8))
			switch r.IntN(10) {
			case 0:
				first, n = 0, uint16(20+r.IntN(150))
			case 1:
				n = uint16(20 + r.IntN(20))
			}
			if core.PGIndexOf(c.Hash(), pgs) == 0 {
				// A gated write that never commits, which the disk logs again.
				h.writeReq(c, uint32(first)*core.BlockSize, fill(int(n)*core.BlockSize, byte(i)|1), Request{Interval: 3, Gated: true, PGs: pgs, Session: 1, Incarnation: 1, Request: uint64(i + 1), Oldest: uint64(i + 1)})
			} else {
				h.numbered(c, first, n, top[c], byte(i)|1)
			}
			if r.IntN(4) > 0 {
				h.settle()
			}
		}
		h.settle()
		// The record is one of a random chunk's: of what it has mapped, or of what is undecided.
		var at core.LBA
		for at == 0 {
			c := chunk(uint32(10 + r.IntN(chunks)))
			if e, ok := h.s.Index().Lookup(testPool, c, uint16(r.IntN(188))); ok {
				at = e.Header
			}
			if ci, ok := h.s.chunkOf[PoolChunk{testPool, c}]; ok && at == 0 {
				for _, oi := range h.s.chunks[ci].pending {
					if its := h.s.ops[oi].items; len(its) > 0 && r.IntN(3) == 0 {
						at = its[r.IntN(len(its))].lba
					}
				}
			}
		}
		h.disk.FlipBit(at, 60, 1)
		restart(h)
		if h.s.Err() != nil || h.s.LostLSN() == 0 {
			return
		}
		runs++
		missing, n := map[core.ChunkID]bool{}, 0
		for _, rec := range h.records {
			for _, e := range rec.entries {
				if rec.lsn == h.s.LostLSN() {
					missing[e.Chunk] = true
				}
			}
		}
		ls := make([][]ChunkVersion, pgs)
		for pg := range uint32(pgs) {
			got, _ := h.peerState(pg, pgs)
			for _, p := range got {
				if p.Doubt == 0 {
					if missing[p.Chunk] && p.Whole != 0 {
						unsaid++
					}
					continue
				}
				n++
				if missing[p.Chunk] {
					torn++
				} else {
					sound++
				}
				ls[pg] = append(ls[pg], ChunkVersion{Chunk: p.Chunk, Version: top[p.Chunk]})
			}
		}
		doubted, most = doubted+n, max(most, n)
		for pg := range uint32(pgs) {
			h.sync(h.persist(pg, pgs, 4, ls[pg]))
			for _, l := range ls[pg] {
				if _, ok := h.s.chunkOf[PoolChunk{testPool, l.Chunk}]; ok {
					h.settleChunk(l.Chunk, h.s.Settled(testPool, l.Chunk))
				}
				id := h.recoverWrite(Request{Pool: testPool, Chunk: l.Chunk, HasVer: true, Ver: l.Version, Interval: 4, Buf: recoveryBuf(h, map[uint16]byte{0: 1})})
				h.settle()
				if rep, ok := h.replies[id]; !ok || rep.Err != nil {
					full++
					return
				}
			}
		}
		if seed%2 == 0 {
			x.half()
			if !h.s.checkpointing {
				h.s.beginCheckpoint(&h.ctx, true, &h.out)
				h.take()
			}
			h.settle()
			x.half()
		}
		restart(h)
		if h.s.LostLSN() == 0 {
			passed[seed%2]++
		}
		for pg := range uint32(pgs) {
			got, _ := h.peerState(pg, pgs)
			for _, p := range got {
				if p.Doubt != 0 && h.s.LostLSN() == 0 {
					stale++
				}
				if p.Doubt != 0 {
					left[seed%2]++
				}
			}
		}
	})
	t.Logf("%d runs past a lost record: %d chunks doubted, at most %d of %d in a run; %d of them miss nothing, %d miss a part; %d chunks of the lost record unsaid; %v doubts after the refills, a checkpoint and a second restart; %d runs ended on a full disk; %v second starts find no lost record, with %d doubts", runs, doubted, most, chunks, sound, torn, unsaid, left, full, passed, stale)
}
