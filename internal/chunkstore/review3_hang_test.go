package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Waiting writes hold the pool but for less than the held write's blocks take, on a disk past its limit: each write
// is answered, with room or without, in bounded time.
func TestReview3AHeldWriteThatFindsNoBufferDoesNotHangTheWaitingWrites(t *testing.T) {
	t.Parallel()
	for _, hole := range []int{0, 1, 3, 8, 15} {
		x := newReservedHeldRun(t, 16)
		x.fillTo(17)
		var ballast []core.IOBuf
		squeeze := func() {
			for x.h.pool.Available() > hole*core.BlockSize {
				b, err := x.h.pool.Alloc(core.BlockSize)
				if err != nil {
					break
				}
				ballast = append(ballast, b)
			}
		}
		answered, failed, stuck, short := 0, 0, false, 0
		for round := 0; round < 60 && !stuck; round++ {
			var ids []uint64
			for range 32 {
				ids = append(ids, x.h.write(chunk(1+uint32(x.r.Below(2))), uint32(x.r.Below(16))*4*core.BlockSize, fill(4*core.BlockSize, 1), 0))
			}
			squeeze()
			steps := 0
			for ; steps < 20000 && x.h.step(); steps++ {
				if rl := &x.h.s.cl.relog; rl.failed && rl.reads > 0 {
					short++
				}
				squeeze()
			}
			for _, id := range ids {
				if r, ok := x.h.replies[id]; !ok {
					stuck = true
				} else if answered++; r.Err != nil {
					failed++
				}
			}
			if stuck {
				t.Errorf("hole %d, round %d: writes unanswered after %d steps; %d answered, %d failed; relog %+v; stalled %v",
					hole, round, steps, answered, failed, x.h.s.cl.relog, x.h.s.log.Stalled())
			}
			for _, b := range ballast {
				x.h.pool.Free(b)
			}
			ballast = nil
		}
		t.Logf("hole %d: %d answered, %d failed, %d steps with a relog short of a buffer, relogged %d", hole, answered, failed, short, x.h.s.cl.relog.bytes)
	}
}

// As above with no ballast: clients that send a write for each buffer the pool has, as the TCP driver's do, on a pool
// of the daemon's kind with its reserves, and one undecided write as large as theirs.
func TestReview3ClientsThatFillThePoolAreAnsweredWhileAWriteIsHeld(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{true, false} {
		for _, blocks := range []int{16} {
			for _, chunks := range []int{20, 30, 36} {
				geo := disklog.Geometry{SegmentBlocks: 128, SegmentCount: 512}
				if blocks == 64 {
					geo = disklog.Geometry{SegmentBlocks: 256, SegmentCount: 256}
				}
				l := newPoolLoad(t, geo, 16<<20, chunks, blocks, 1<<20)
				l.sync(l.persist(0, 1, 2, nil))
				if held {
					l.gated(chunk(900), 0, fill(blocks*core.BlockSize, 0x5a), 2)
				}
				l.settle()
				per := core.BlocksPerChunk / blocks
				sent, answered, failed, idle := 0, 0, 0, 0
				for idle < 60000 && answered < 20*chunks*per {
					for sent < 20*chunks*per {
						c, at := sent/per, sent%per
						if sent >= chunks*per {
							c, at = int(l.r.Below(uint64(chunks))), int(l.r.Below(uint64(per)))
						}
						if !l.send(c, at*blocks) {
							break
						}
						sent++
					}
					if !l.step() {
						l.tick(second / 10)
						l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
						l.take()
					}
					idle++
					for id := range l.open {
						if rp, ok := l.replies[id]; ok {
							if rp.Err != nil {
								failed++
							}
							delete(l.open, id)
							answered++
							idle = 0
						}
					}
				}
				t.Logf("blocks %d chunks %d: sent %d answered %d failed %d, free %d outside %d, pool %d free", blocks, chunks, sent, answered, failed, l.s.log.FreeSegments(), l.s.log.FreeOutsideReserve(), l.pool.Available())
				t.Logf("held %v relogged %d, floor %+v, stats %+v window %d reserve %d", held, l.s.cl.relog.bytes, l.s.ReplayFloor(), l.s.CleanStats(), l.s.cfg.Log.MaxReplayBytes, l.s.log.Reserve())
				if len(l.open) > 0 {
					t.Errorf("%d writes unanswered after %d steps: relog %+v stalled %v", len(l.open), idle, l.s.cl.relog, l.s.log.Stalled())
				}
			}
		}
	}
}

// newReservedHeldRun is newHeldRun with the reserves of a daemon's pool.
func newReservedHeldRun(t *testing.T, blocks int) *heldRun {
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	recovery, cleaning := RecoveryReserve(cfg), CleaningReserve(cfg)
	p := sim.NewPool(16<<20+recovery+cleaning, 0)
	p.ReserveCleaning(recovery, cleaning)
	h := newHarnessWithPool(t, cfg, geo, p, sim.DefaultDiskSettings())
	h.merging = true
	h.inv.Off(invReads)
	z := chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(z, 0, fill(blocks*core.BlockSize, 0x5a), 2)
	h.settle()
	return &heldRun{h: h, z: z, v: uint64(h.s.Newest(testPool, z)), it: *oldestHeld(h.s), cfg: cfg, geo: geo,
		last: map[[2]uint32][]byte{}, r: core.NewRand(7)}
}
