package disklog_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// written is a record as its round wrote it.
type written struct {
	lba            core.LBA
	hdr            []byte
	landed, rotted bool
}

// Rounds in both lanes, checkpoints and power cuts that land any of the sectors in flight; in half of the seeds one
// header that landed then rots, in its LSN field or, when it ends in its first sector, anywhere. A start keeps every
// acknowledged record or reports it lost, and reports no other lost; with no rot it loses nothing and never refuses.
// The seeds with rot run at commit_depth 1: over it, rot between two rounds in flight can make a later start report a
// torn round lost (docs/design/disk-recovery.md).
func TestRotAndPowerCutsAreToldApart(t *testing.T) {
	t.Parallel()
	var lost, torn, refused int
	seeds.Run(t, 1, 60, func(seed uint64) {
		r := core.NewRand(sim.Salted(seed))
		rots := seed%2 == 0
		cfg := testConfig(0)
		if !rots {
			cfg.CommitDepth = int(r.Range(1, 4))
		}
		h := slotHarness(t, 1024, 32, cfg)
		defer h.sayStarts()
		recs := map[uint64]*written{}
		h.onWrite = func(a core.Action) {
			if h.log == nil || h.rec != nil {
				return
			}
			var img []byte
			for _, v := range a.Vec {
				img = append(img, h.pool.Bytes(v.Buf)[:v.Len]...)
			}
			if len(a.Vec) == 0 {
				img = append(img, h.pool.Bytes(a.Buf)[:a.Len]...)
			}
			at := a.LBA
			if uint64(at)%uint64(h.geo.SegmentBlocks) == 0 {
				at, img = at+1, img[core.BlockSize:]
			}
			if string(img[:4]) == "RSRC" {
				n := int(binary.LittleEndian.Uint16(img[6:])) * core.BlockSize
				recs[binary.LittleEndian.Uint64(img[lsnByte:])] = &written{lba: at, hdr: slices.Clone(img[:n])}
			}
		}
		version := uint64(0)
		put := func() {
			version++
			s := disklog.Hot
			if r.Chance(1, 3) {
				s = disklog.Cold
			}
			h.submit(s, h.chunkWrite(uint32(r.Below(6)), 0, []uint16{1, 1, 1, 2, 7, 110, 160, 200}[r.Below(8)], version))
		}
		steps := func(n uint64) {
			for ; n > 0 && len(h.pending) > 0; n-- {
				if i := int(r.Below(uint64(len(h.pending)))); h.eligible(i) {
					h.step(i)
				}
			}
		}
		var base uint64
		for range 3 {
			for range r.Range(1, 6) {
				put()
				steps(r.Below(5))
			}
			if r.Chance(1, 3) {
				h.run()
				base = h.log.DurableLSN()
				h.checkpointRuns(nil, 0)
			}
			for range r.Below(uint64(cfg.CommitDepth) + 2) {
				put()
			}
			steps(r.Below(uint64(2*cfg.CommitDepth + 1)))
			acked := h.log.DurableLSN()
			land := r.Range(0, 2)
			h.disk.CrashSectors(func(int, core.LBA, int) bool { return r.Below(2) < land })
			var landed []uint64
			for l, x := range recs {
				if x.landed = x.landed || bytes.Equal(h.read(x.lba, uint64(len(x.hdr)/core.BlockSize)), x.hdr); x.landed {
					landed = append(landed, l)
				} else {
					torn++
				}
			}
			slices.Sort(landed)
			if rots && len(landed) > 0 {
				k := len(landed)
				if r.Chance(3, 4) {
					k = min(k, 3)
				}
				if x := recs[landed[len(landed)-1-int(r.Below(uint64(k)))]]; !x.rotted {
					at, bits := lsnByte, uint64(64)
					if end := kindByte + 34 + 4*int(binary.LittleEndian.Uint32(x.hdr[44:])); end <= 512 && r.Chance(1, 2) {
						at = []int{durableByte, int(r.Below(uint64(end - 7)))}[r.Below(2)]
					}
					if r.Chance(1, 2) {
						bits = 5
					}
					b := int(r.Below(bits))
					disklogtest.RotHeader(h.disk, x.lba, at+b/8, 1<<(b%8))
					x.rotted = true
				}
			}
			for start := range 2 {
				res := h.recover(disklog.ModeOpen)
				if res.err != nil {
					if !rots {
						t.Fatalf("seed %d: a log with no damage, acknowledged to LSN %d, did not open: %v", seed, acked, res.err)
					}
					refused++
					return
				}
				got, gone := res.lsns(), lostLSNs(res)
				for l := base + 1; l <= acked; l++ {
					if !slices.Contains(got, l) && !slices.Contains(gone, l) {
						t.Fatalf("seed %d: LSN %d of %d acknowledged neither replays nor is lost: replayed %v, lost %v", seed, l, acked, got, gone)
					}
				}
				for _, l := range gone {
					if x := recs[l]; x == nil || !x.rotted {
						t.Fatalf("seed %d: LSN %d is lost, whose header did not rot: %+v; replayed %v, lost %v", seed, l, x, got, gone)
					}
				}
				lost += len(gone)
				acked = res.durable
				for l := range recs {
					if l > acked {
						delete(recs, l)
					}
				}
				if start == 0 {
					h.crashLanding()
				}
			}
		}
	})
	if seeds.Default() && (lost == 0 || torn == 0) {
		t.Fatalf("seeds missed a case: %d records lost, %d headers torn, %d starts refused", lost, torn, refused)
	}
}
