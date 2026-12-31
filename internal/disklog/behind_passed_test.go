package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Two rounds in flight together end the cold lane, and one start sees neither: it writes over the first alone, with zeros or a dead header. A checkpoint
// passes the second, taken by that start, or by the next, which calls the second lost. The lane then takes writes, and a later start misreads the one round that
// names that checkpoint. It has every acknowledged write, says which is gone, or refuses the disk; the start after it, which reads every block well, has them all.
func TestAWriteBehindAnOutrankedRecordThatACheckpointPassedIsKept(t *testing.T) {
	opened := 0
	for i := range 3 * 2 {
		how, itself := []string{"zeros", "damaged", "fails"}[i%3], i/3 == 1
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		h.submit(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
		h.submit(disklog.Cold, h.chunkWrite(6, 0, 1, 6))
		h.run()
		h.wrong = map[core.LBA][]byte{}
		evs := h.eventsOf(disklog.Durable)
		first, second := evs[len(evs)-2].LBA, evs[len(evs)-1].LBA
		h.wrong[second] = make([]byte, core.BlockSize)
		heal := h.failReads(h.misreads(first, how, nil)...)
		h.crashLanding()
		one := h.recover(disklog.ModeOpen)
		if one.err != nil && how != "zeros" {
			continue
		}
		if one.err != nil || one.holds(5) || one.holds(6) {
			t.Fatalf("setup: start 1: %v", one)
		}
		opened++
		if itself {
			h.checkpointAll()
			h.put(disklog.Hot, h.chunkWrite(20, 0, 1, 9)) // names the checkpoint
		}
		heal()
		clear(h.wrong)
		h.crashLanding()
		if two := h.recover(disklog.ModeOpen); two.err != nil || !itself && len(two.outranked) != 1 {
			t.Fatalf("setup: start 2: %v, outranked %v", two, lsnsOf(two.outranked))
		}
		if !itself {
			h.checkpointAll()
			h.put(disklog.Hot, h.chunkWrite(20, 0, 1, 9))
		}
		round := h.geo.LBA(h.laneOpen("hot"), 0)
		h.crashLanding()
		if three := h.recover(disklog.ModeOpen); three.err != nil || !three.holds(20) {
			t.Fatalf("setup: start 3: %v", three)
		}
		h.put(disklog.Cold, h.chunkWrite(30, 0, 1, 9))
		h.crashLanding()
		h.wrong[round], h.wrong[round+1] = make([]byte, core.BlockSize), make([]byte, core.BlockSize)
		four := h.recover(disklog.ModeOpen)
		if four.err == nil && !four.holds(20) && len(four.lostRecords) == 0 {
			t.Errorf("first %s, passed by start 1 %v: start 4: write 20, acknowledged, is gone with no word: %v, outranked %v", how, itself, four, lsnsOf(four.outranked))
		}
		clear(h.wrong)
		h.crashLanding()
		if five := h.recover(disklog.ModeOpen); five.err != nil || !five.holds(20) || !five.holds(30) {
			t.Errorf("first %s, passed by start 1 %v: start 5 reads every block well: %v, outranked %v", how, itself, five, lsnsOf(five.outranked))
		}
	}
	if opened < 4 {
		t.Errorf("%d disks opened without the rounds", opened)
	}
}
