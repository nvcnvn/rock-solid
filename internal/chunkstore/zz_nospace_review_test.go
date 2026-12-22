package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

func TestZZNoSpace(t *testing.T) {
	for _, segs := range []uint32{1024, 2048, 4096} {
		for _, pool := range []int{16 << 20, 64 << 20} {
			for _, pct := range []int{20, 40, 60} {
				for _, blocks := range []int{16, 32} {
					t.Run(fmt.Sprintf("segs %d pool %d live %d%% blocks %d", segs, pool>>20, pct, blocks), func(t *testing.T) {
						geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: segs}
						l := newPoolLoad(t, geo, pool, int(geo.DiskBlocks())*pct/100/core.BlocksPerChunk, blocks, 1<<20)
						was := l.harness.s.cl.noVictim
						n := 0
						l.harness.s.cl.noVictim = func() {
							s := l.s
							if n++; n == 1 {
								why := map[string]int{}
								room := s.log.CleanerRoom()
								for seg := uint32(1); seg < geo.SegmentCount; seg++ {
									u, st := s.log.Usage(seg)
									w, _, _ := s.judge(seg, room)
									why[fmt.Sprintf("%s/state%d/meta%v", w, u.State, st == disklog.Meta)]++
								}
								t.Logf("fail: outside %d reserve %d fill %d of %d (room %d), open %d, checkpointing %v queued %d ckptStalled %v floor %d rp %d window %d why %v", s.log.FreeOutsideReserve(), s.log.Reserve(), s.Fill(), geo.DiskBlocks(), s.Room(), len(l.open), s.checkpointing, s.log.Queued(), s.log.CheckpointStalled(), s.log.ReplayFloor(), s.replayPoint(), s.cfg.Log.MaxReplayBytes>>20, why)
							}
							was()
						}
						l.run(1 << 16)
					})
				}
			}
		}
	}
}
