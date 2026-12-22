package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// relogAheadConfig logs a record per item, so a burst of items waits in the log, on 16-block
// segments, or on chunk slots when whole.
func relogAheadConfig(whole bool) (Config, disklog.Geometry) {
	geo := disklog.Geometry{SegmentBlocks: 16, SegmentCount: 48}
	if whole {
		geo = slotGeometry
	}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 64 * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.Log.MaxRecordBytes = 4 * core.BlockSize
	cfg.CleanFree = 4
	return cfg, geo
}

// relogAheadWorkload holds gated write v1 of chunk z, ages it to just short of a window, then
// submits in one go other chunks' writes, newer gated writes of z overlapping v1 and a gated punch
// of v1's first block, so the relog of v1 starts while they wait in the log and goes ahead of them.
// A checkpoint then lets the floor pass v1's first record before the decision, which keeps z's
// newest write, or v1 alone when keepOldest.
func relogAheadWorkload(keepOldest, whole bool) func(h *harness) {
	return func(h *harness) {
		h.inv.Off(invReads)
		z := chunk(3)
		r := core.NewRand(7)
		other := func() uint64 {
			data := make([]byte, 2*core.BlockSize)
			r.Fill(data)
			return h.write(chunk(1+uint32(r.Below(2))), uint32(r.Below(16))*2*core.BlockSize, data, 0)
		}
		h.sync(h.persist(0, 1, 2, nil))
		if whole {
			h.gated(z, 0, fill(core.ChunkSize, 0x11), 2)
		} else {
			h.gated(z, 0, fill(2*core.BlockSize, 0x11), 2)
		}
		h.settle()
		v1 := h.s.Newest(testPool, z)
		for f := h.s.ReplayFloor(); f.LagBytes+6*core.BlockSize < f.WindowBytes; f = h.s.ReplayFloor() {
			h.sync(other())
		}
		for range 6 {
			other()
		}
		h.gated(z, core.BlockSize, fill(2*core.BlockSize, 0x22), 2)
		if whole {
			h.gated(z, 0, fill(core.ChunkSize, 0x44), 2)
		}
		p := h.change(z)
		h.send(p, change{c: z, off: 0, n: core.BlockSize})
		h.s.Punch(&h.ctx, Request{Pool: testPool, ID: p, Chunk: z, Off: 0, Len: core.BlockSize, Interval: 2, Gated: true}, &h.out)
		h.take()
		h.gated(z, 4*core.BlockSize, fill(core.BlockSize, 0x33), 2)
		for range 6 {
			other()
		}
		h.settle()
		h.s.beginCheckpoint(&h.ctx, true, &h.out)
		h.settle()
		for range 4 {
			h.sync(other())
		}
		keep, missing := h.s.Newest(testPool, z), []ChunkVersion(nil)
		if keepOldest {
			keep, missing = v1, []ChunkVersion{{Chunk: z, Version: v1}}
		}
		h.sync(h.persist(0, 1, 3, missing))
		h.settleChunk(z, keep)
		h.s.beginCheckpoint(&h.ctx, true, &h.out)
		h.settle()
	}
}

// [property] A relog of held write v1 lands between v1's first record and the newer writes and
// punch of its chunk queued before it, on the shared lane or, for a whole-chunk write, as its
// header alone on the slot lane, and every crash point of the workload, a manifest past v1's first
// record before the decision among them, recovers to what was acknowledged.
func TestEveryCrashPointOfARelogAheadOfQueuedWritesRecovers(t *testing.T) {
	t.Parallel()
	for _, whole := range []bool{false, true} {
		for _, keepOldest := range []bool{false, true} {
			t.Run(fmt.Sprintf("whole %v keep oldest %v", whole, keepOldest), func(t *testing.T) {
				t.Parallel()
				cfg, geo := relogAheadConfig(whole)
				h := newHarnessOn(t, cfg, geo)
				relogAheadWorkload(keepOldest, whole)(h)
				got := h.logged(0, chunk(3))
				if len(got) < 2 || got[1] != got[0] {
					t.Fatalf("v1 was not logged again ahead of the writes of its chunk queued before it: %v", got)
				}
				t.Logf("%d actions; chunk 3's records: %v", h.executed, got)
				crashEveryAction(t, cfg, &geo, relogAheadWorkload(keepOldest, whole), true)
			})
		}
	}
}
