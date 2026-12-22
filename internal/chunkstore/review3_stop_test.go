package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The store stops for an error of its own, not the log's, while writes wait behind the held write's read, or with a
// stalled log and a victim being cleaned, as before the change: who answers the waiting writes?
func TestReview3AStopWhileWritesWait(t *testing.T) {
	for _, behind := range []string{"the held read", "a cleaner's read"} {
		stops, unanswered := 0, 0
		for seed := range uint64(8) {
			x := newHeldRun(t)
			x.h.light = true
			x.r = core.NewRand(592000 + seed)
			if behind != "the held read" {
				x.h.sync(x.h.persist(0, 1, 3, []ChunkVersion{{Chunk: x.z, Version: x.v}}))
				x.h.settleChunk(x.z, x.v)
			}
			x.fillTo(17)
			for round := 0; round < 60; round++ {
				var ids []uint64
				for range 32 {
					ids = append(ids, x.h.write(chunk(1+uint32(x.r.Below(2))), uint32(x.r.Below(16))*4*core.BlockSize, fill(4*core.BlockSize, 1), 0))
				}
				stopped := false
				for n := 0; n < 20000; n++ {
					if !stopped && x.h.s.log.Stalled() && slices.ContainsFunc(x.h.queue, func(a core.Action) bool {
						return a.Kind == core.ActDiskRead && a.IO&cleanIOBit != 0 && (a.IO&relogIOBit != 0) == (behind == "the held read")
					}) {
						x.h.s.stop(&x.h.ctx, errors.New("stopped"), &x.h.out)
						x.h.take()
						stopped = true
						stops++
					}
					if !x.h.step() {
						break
					}
				}
				if stopped {
					for _, id := range ids {
						if _, ok := x.h.replies[id]; !ok {
							unanswered++
						}
					}
					break
				}
			}
		}
		t.Logf("behind %s: %d stops, %d writes never answered", behind, stops, unanswered)
	}
}
