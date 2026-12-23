package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Reads find a buffer beside more writes than the pool holds, on the settings a storage node runs, whatever the
// writes' length: one longer than a log record (254 blocks) is stored in several, each in a buffer of its own.
// So many clients each send a write, and again once it is answered, or after ClientRetryAfter once refused.
func TestReadsFindBuffersBesideLongWrites(t *testing.T) {
	const pool, small = 64 << 20, 8
	for _, tc := range []struct{ long, blocks, short int }{{64, 256, 1024}, {16, 1024, 1024}} {
		t.Run(fmt.Sprintf("%d of %d blocks, %d of %d", tc.long, tc.blocks, tc.short, small), func(t *testing.T) {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 256}, pool, 40, small, 1<<20)
			l.share = WriteShare(appendHead(nil, KindWrite, 1), pool)
			type write struct {
				blocks int
				copies [2]core.IOBuf
			}
			open := map[uint64]write{}
			reads := map[uint64]bool{}
			var answered, refused, failed, sent, most, flying int
			var next core.Tick
			// waiting is when each client that has no write out sends its next, by the write's blocks.
			waiting := map[int][]core.Tick{small: make([]core.Tick, tc.short), tc.blocks: make([]core.Tick, tc.long)}
			send := func(blocks int) bool {
				buf, err := l.pool.AllocShare(blocks*core.BlockSize, l.share)
				if err != nil {
					return false
				}
				w := write{blocks: blocks}
				for i := range w.copies {
					w.copies[i], _ = l.pool.Alloc(blocks * core.BlockSize)
				}
				id := l.id()
				open[id] = w
				off := uint32(l.r.Below(uint64(core.BlocksPerChunk/blocks))) * uint32(blocks) * core.BlockSize
				l.s.Write(&l.ctx, Request{ID: id, Pool: testPool, Chunk: chunk(uint32(l.r.Below(40))), Off: off, Len: uint32(blocks * core.BlockSize), Buf: buf}, &l.out)
				l.take()
				sent++
				return true
			}
			const run = 2 * second
			for start := l.ctx.Now; l.ctx.Now-start < run || len(open)+len(reads) > 0; {
				for _, blocks := range []int{tc.blocks, small} {
					for q := waiting[blocks]; blocks > 0 && l.ctx.Now-start < run && len(q) > 0 && q[0] <= l.ctx.Now && send(blocks); q = waiting[blocks] {
						waiting[blocks] = q[1:]
					}
				}
				flying = max(flying, len(open))
				most = max(most, l.pool.Used())
				if l.ctx.Now-start < run && l.ctx.Now >= next {
					next = l.ctx.Now + 5_000
					reads[l.read(chunk(uint32(l.r.Below(40))), 0, 32*core.BlockSize)] = true
				}
				if !l.step() {
					l.tick(1_000)
					l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
					l.take()
				}
				for id, w := range open {
					rp, ok := l.replies[id]
					if !ok {
						continue
					}
					at := l.ctx.Now
					if rp.Err != nil {
						failed++
						at += ClientRetryAfter
					}
					waiting[w.blocks] = append(waiting[w.blocks], at)
					for _, b := range w.copies {
						if b != core.NoBuf {
							l.pool.Free(b)
						}
					}
					delete(open, id)
				}
				for id := range reads {
					if rp, ok := l.replies[id]; ok {
						if answered++; rp.Err != nil {
							refused++
						} else if rp.Buf != core.NoBuf {
							l.pool.Free(rp.Buf)
						}
						delete(reads, id)
					}
				}
			}
			t.Logf("writes in flight up to %d hold up to %d of %d MiB; %d of %d reads and %d of %d writes refused; share at rest %d", flying, most>>20, pool>>20, refused, answered, failed, sent, l.pool.Shared())
			if refused+failed > 0 {
				t.Errorf("%d of %d reads and %d of %d writes found no buffer", refused, answered, failed, sent)
			}
		})
	}
}
