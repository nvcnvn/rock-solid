package chunkstore

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// What a peering reply costs per chunk by what its map holds.
func TestZZPeerCost(t *testing.T) {
	for _, shape := range []string{"one block", "whole punched", "punched block by block"} {
		h := newHarnessOnDisk(t, testConfig(), disklog.Geometry{SegmentBlocks: 1024, SegmentCount: 400}, 0, sim.DefaultDiskSettings())
		h.light, h.merging = true, true
		const chunks = 400
		for c := range uint32(chunks) {
			h.write(chunk(c), 0, fill(core.BlockSize, 1), 0)
			if shape != "one block" {
				for b := uint32(1); b < 1024; b += 2 {
					h.write(chunk(c), b*core.BlockSize, fill(core.BlockSize, 1), 0)
				}
				h.settle()
				if shape == "whole punched" {
					h.punch(chunk(c), 0, core.ChunkSize, 0)
				} else {
					for b := uint32(0); b < 1024; b += 1 {
						h.punch(chunk(c), b*core.BlockSize, core.BlockSize, 0)
					}
				}
			}
			h.settle()
		}
		var dst []ChunkPeer
		n, start := 0, time.Now()
		for time.Since(start) < 300*time.Millisecond {
			dst = h.s.ix.PGChunks(dst[:0], testPool, 0, 1)
			n++
		}
		el := time.Since(start) / time.Duration(n)
		empty := 0
		for _, c := range dst {
			if c.Empty {
				empty++
			}
		}
		t.Logf("%s: %d chunks, %d empty, %v per reply, %v per chunk", shape, len(dst), empty, el, el/time.Duration(len(dst)))
	}
}

// How long the store leaves a loop's ordinary pool without a free block, clients taking each one freed.
func TestZZPoolDry(t *testing.T) {
	for _, chunks := range []int{14, 22, 24} {
		for _, slow := range []core.Tick{0, 2_000} {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1024}, 64<<20, chunks, 16, 1<<20)
			longest, since, held, last := core.Tick(0), core.Tick(0), core.Tick(0), core.Tick(0)
			l.failIf = func(_ int, a *core.Action) bool {
				if a.Kind == core.ActDiskWrite {
					l.tick(slow) // a disk of about 125 MB/s
				}
				now := l.ctx.Now
				if !l.s.Admitting() {
					held += now - last
				}
				last = now
				if l.pool.LargestFree() >= 32*core.BlockSize {
					since = 0
					return false
				}
				if since == 0 {
					since = now
				}
				longest = max(longest, now-since)
				return false
			}
			l.run(1 << 17)
			t.Logf("%d chunks, slow %d: longest without 128 KiB free %.2f s, writes held for tokens %.2f s of %.2f s, room %d fill %d", chunks, slow, float64(longest)/1e6, float64(held)/1e6, float64(l.ctx.Now)/1e6, l.s.Room(), l.s.Fill())
		}
	}
}

// What a client's 4 KiB reads get from a store whose clients keep more writes in flight than the pool holds.
func TestZZReadsBesideWrites(t *testing.T) {
	for _, inFlight := range []int{64, 1 << 20} {
		for _, chunks := range []int{14, 24} {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1024}, 64<<20, chunks, 16, inFlight)
			reads, refused := map[uint64]bool{}, 0
			total, heldAt := 0, 0
			var next core.Tick
			for n := 0; n < 20000; {
				for l.send(int(l.r.Below(uint64(chunks))), int(l.r.Below(64))*16) {
					n++
				}
				if l.ctx.Now >= next {
					next = l.ctx.Now + 5_000
					id := l.read(chunk(uint32(l.r.Below(uint64(chunks)))), 0, core.BlockSize)
					reads[id] = true
					total++
					if !l.s.Admitting() {
						heldAt++
					}
				}
				if !l.step() {
					l.tick(second / 10)
				}
				for id := range l.open {
					if _, ok := l.replies[id]; ok {
						delete(l.open, id)
					}
				}
				for id := range reads {
					if rp, ok := l.replies[id]; ok {
						if rp.Err != nil {
							refused++
						} else {
							l.pool.Free(rp.Buf)
						}
						delete(reads, id)
					}
				}
			}
			t.Logf("%d writes in flight at most, %d chunks: %d of %d reads refused for want of a buffer; %d sent while a write was held for tokens", inFlight, chunks, refused, total, heldAt)
		}
	}
}
