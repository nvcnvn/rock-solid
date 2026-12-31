package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A start misreads the last acknowledged records of a lane, and nothing on the disk shows a gap in front of them after: it misread the one before too, and so
// wrote over none of them, or its lane went on over the first. A checkpoint passes those, and the lane takes a write. A later start that misreads the round naming that
// checkpoint has every acknowledged write, says which is gone, or refuses the disk; the start after it, which reads every block well, has them all.
func TestAWriteBehindUnseenRecordsWithNoGapInFrontIsKept(t *testing.T) {
	for i := range 2 * 3 * 2 * 2 * 3 {
		depth, unseen, checkpoints, itself, over := 1+i%2, uint32(1+i/2%3), 1+i/6%2, i/12%2 == 1, uint32(i/24)
		t.Run(fmt.Sprintf("commit_depth %d, %d unseen, %d written over, %d checkpoints, passed by start 1 %v", depth, unseen, over, checkpoints, itself), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = depth
			h := slotHarness(t, core.BlocksPerChunk, 40, cfg)
			h.byLog = true
			fill := func() { // the hot lane's next round of 200 blocks opens a segment
				for seg, v := h.laneOpen("hot"), uint32(0); h.laneOpen("hot") == seg; v++ {
					h.put(disklog.Hot, h.chunkWrite(100+v, 0, 200, h.acked()+1))
				}
				for v := range uint32(4) {
					h.put(disklog.Hot, h.chunkWrite(100+v, 0, 200, h.acked()+1))
				}
			}
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
			h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 2))
			old := h.eventsOf(disklog.Durable)
			at := old[len(old)-1].LBA
			h.checkpointAll()
			h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 2)) // names the checkpoint
			for v := range unseen {
				h.put(disklog.Cold, h.chunkWrite(10+v, 0, 1, 5))
			}
			h.wrong = map[core.LBA][]byte{}
			for b := range core.LBA(2 * (1 + unseen)) {
				if b >= 2 || over == 0 {
					h.wrong[at+b] = make([]byte, core.BlockSize)
				}
			}
			h.crashLanding()
			if one := h.recover(disklog.ModeOpen); one.err != nil || one.holds(10) {
				t.Fatalf("setup: start 1: %v", one)
			}
			next, round := uint32(20), uint32(0)
			pass := func() {
				for range checkpoints {
					fill()
					h.checkpointAll()
					h.put(disklog.Hot, h.chunkWrite(next, 0, 200, 9)) // names the checkpoint
					next, round = next+1, h.laneOpen("hot")
				}
			}
			for v := range 3 * over {
				h.put(disklog.Hot, h.chunkWrite(60+v, 0, 1, 9))
			}
			for v := range over {
				h.put(disklog.Cold, h.chunkWrite(40+v, 0, 1, 9))
			}
			if itself {
				pass()
			}
			clear(h.wrong)
			h.crashLanding()
			if two := h.recover(disklog.ModeOpen); two.err != nil {
				t.Fatalf("setup: start 2: %v", two)
			}
			if !itself {
				pass()
				h.crashLanding()
				if three := h.recover(disklog.ModeOpen); three.err != nil {
					t.Fatalf("setup: start 3: %v", three)
				}
			}
			h.put(disklog.Cold, h.chunkWrite(30, 0, 1, 9))
			t.Logf("write 30 in segment %d, the unseen in %d, the naming round in %d", h.laneOpen("cold"), at/core.LBA(h.geo.SegmentBlocks), round)
			h.crashLanding()
			h.wrong[h.geo.LBA(round, 0)], h.wrong[h.geo.LBA(round, 1)] = make([]byte, core.BlockSize), make([]byte, core.BlockSize)
			four := h.recover(disklog.ModeOpen)
			t.Logf("start 4: %v, outranked %v, manifest %+v", four, lsnsOf(four.outranked), four.manifest)
			if four.err == nil && !four.holds(next-1) && len(four.lostRecords) == 0 {
				t.Errorf("start 4: write %d, acknowledged, is gone with no word: outranked %v", next-1, lsnsOf(four.outranked))
			}
			clear(h.wrong)
			h.crashLanding()
			if five := h.recover(disklog.ModeOpen); five.err != nil || !five.holds(next-1) || !five.holds(30) {
				t.Errorf("start 5 reads every block well: %v, outranked %v", five, lsnsOf(five.outranked))
			}
		})
	}
}
