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
	l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 1024, SegmentCount: 1024}, 64<<20, 550, 64, 1<<20)
	longest, since := core.Tick(0), core.Tick(0)
	heldTokens := core.Tick(0)
	var last core.Tick
	l.onStep = func(int, *core.Action) {
		now := l.ctx.Now
		if !l.s.Admitting() {
			heldTokens += now - last
		}
		last = now
		if l.pool.LargestFree() >= 64*core.BlockSize {
			since = 0
			return
		}
		if since == 0 {
			since = now
		}
		longest = max(longest, now-since)
	}
	l.run(1 << 19)
	t.Logf("longest without 256 KiB free %.2f s, writes held for tokens %.2f s of %.2f s, clean %+v", float64(longest)/1e6, float64(heldTokens)/1e6, float64(l.ctx.Now)/1e6, l.s.CleanStats())
}
