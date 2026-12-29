package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// unseenSegment is a disk that a start opened without its newest acknowledged write, chunk 2: the write opened a segment, whose first two blocks read as
// zeros at that start and well from then on.
func unseenSegment(t *testing.T) (h *harness, seg uint32) {
	t.Helper()
	h = slotHarness(t, 2*core.BlocksPerChunk, 24, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	seg = h.laneOpen("cold")
	h.crashLanding()
	h.startUnseeing(seg)
	return h, seg
}

// startUnseeing starts the disk with the first two blocks of seg read as zeros at that start alone.
func (h *harness) startUnseeing(seg uint32) {
	h.t.Helper()
	at := h.geo.LBA(seg, 0)
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(2) || len(res.outranked) > 0 {
		h.t.Fatalf("the start that misreads segment %d: %v", seg, res)
	}
	clear(h.wrong)
}

// The log stops before it writes over an acknowledged write that its start did not see, or a checkpoint passes it, and the next start says it is lost.
func TestAWriteOneStartDidNotSeeIsNotWrittenOver(t *testing.T) {
	for _, c := range []struct {
		name string
		use  func(h *harness)
	}{
		{"a lane opens its segment", func(h *harness) { h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3)) }},
		{"a slot takes it", func(h *harness) {
			for v := range uint32(3) {
				if it := h.whole(10+v, 1, chunkData(10+v, 1)); h.log.SlotAvailable(h.pool, it.Buf) {
					h.submit(disklog.Hot, it)
				} else {
					h.pool.Free(it.Buf)
				}
				h.log.OnEvent(&h.ctx, &core.Event{}, &h.out)
				h.absorb()
				h.run()
			}
		}},
		{"a checkpoint passes it", func(h *harness) {
			if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
				t.Fatal(err)
			}
			if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, seg := unseenSegment(t)
			c.use(h)
			h.run()
			var misread *disklog.MisreadError
			if !errors.As(h.log.Err(), &misread) || misread.Segment != seg || misread.LSN == 0 {
				t.Errorf("the log goes on over segment %d: %v", seg, h.log.Err())
			}
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(2) && len(res.outranked) == 0 {
				t.Errorf("an acknowledged write is gone with no word: %v", res)
			}
		})
	}
}
