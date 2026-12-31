package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The last acknowledged writes open a segment of the cold lane that one start does not see. LSN 2 is lost at the next start, whose dead headers lie at its
// place and behind those writes. Once the one at its place reads as zeros, replay reads all of them before it finds the other, and only then takes the first
// for one from before a start. Each later start opens the disk, says LSN 2 and those writes are lost, and has what was acknowledged since.
func TestWhatReplayHoldsBehindAnOutrankedRecordIsLostToo(t *testing.T) {
	for old := uint32(1); old <= 2; old++ { // a third would lie past what replay holds for a dead header
		for since := range uint32(4) {
			h := slotHarness(t, core.BlocksPerChunk, 24, testConfig(0))
			for v := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(1+v, 0, 1, 1))
			}
			for v := range old {
				h.put(disklog.Cold, h.chunkWrite(10+v, 0, 1, 1))
			}
			at := placesOf(h)
			first := at[4]
			h.crashLanding()
			h.wrong = map[core.LBA][]byte{first - 1: make([]byte, core.BlockSize), first: make([]byte, core.BlockSize)}
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(10) {
				t.Fatalf("setup: the start sees the writes: %v", res)
			}
			for v := range since {
				h.put(disklog.Hot, h.chunkWrite(20+v, 0, 1, 1))
			}
			clear(h.wrong)
			h.crashLanding()
			heal := h.failReads(at[2], at[3+uint64(old)]+2)
			if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || len(res.outranked) != int(old) {
				t.Fatalf("setup: %d unseen, %d since: %v, outranked %v; want LSN 2 lost", old, since, res, lsnsOf(res.outranked))
			}
			heal()
			h.wrong[at[2]] = make([]byte, core.BlockSize)
			for start := range 2 {
				h.crashLanding()
				res := h.recover(disklog.ModeOpen)
				if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || len(res.outranked) != int(old) {
					t.Fatalf("%d unseen, %d since, start %d: %v, outranked %v", old, since, start+1, res, lsnsOf(res.outranked))
				}
				for v := range since {
					if !res.holds(20 + v) {
						t.Errorf("%d unseen, start %d: write %d of %d since is gone: %v", old, start+1, v, since, res)
					}
				}
				clear(h.wrong)
			}
		}
	}
}
