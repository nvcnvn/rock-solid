package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// flipHeader damages the header of durable LSN lsn.
func (h *harness) flipHeader(lsn uint64, flips ...flip) {
	h.t.Helper()
	evs := h.eventsOf(disklog.Durable)
	i := slices.IndexFunc(evs, func(ev disklog.Event) bool { return ev.LSN == lsn })
	if i < 0 {
		h.t.Fatalf("LSN %d is not durable", lsn)
	}
	h.flipAll(h.geo.LBA(evs[i].Segment, h.record(evs[i]).Record.Offset), flips)
}

// putTo writes one-block rounds to stream s up to LSN lsn.
func (h *harness) putTo(lsn uint64, s disklog.Stream) {
	h.t.Helper()
	for l := h.acked() + 1; l <= lsn; l++ {
		h.put(s, h.chunkWrite(uint32(l%6), 0, 1, l))
	}
}

// LSN 6's header had its LSN field rot and was reported lost at an earlier start, whose first record took LSN 7. LSN 14, acknowledged and the last, has
// one bit of its LSN field rot, so that it reads 6, alone or beside another field. LSN 6's header checks as its own, and
// both are lost, whichever lane each lies in.
func TestALastHeaderReadingAnEarlierLostLSNIsLost(t *testing.T) {
	for _, six := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		for _, flips := range [][]flip{{{lsnByte, 1 << 3}}, {{lsnByte, 1 << 3}, {kindByte, 0x40}}} {
			h := slotHarness(t, 1024, 16, testConfig(0))
			h.putTo(1, disklog.Hot+disklog.Cold-six)
			h.putTo(6, six)
			h.flipHeader(6, flip{lsnByte, 1 << 6})
			h.crashLanding()
			if res := h.reopen(); res.durable != 6 || res.lost != 6 {
				t.Fatalf("start 1: durable %d, lost %d; want 6 and 6", res.durable, res.lost)
			}
			h.putTo(12, six)
			h.putTo(13, disklog.Hot+disklog.Cold-six)
			h.flipHeader(14, flips...)
			h.crashLanding()
			h.wantLost(13, 6, 13)
		}
	}
}

// LSN 3 is durable, a later header says so, and its header fails its read or its length rotted; LSN 5, acknowledged and
// the last, has an entry's kind rot and names itself. Both are lost, whichever lane each lies in.
func TestAHoleNamingItsLSNIsNotUsedForAnother(t *testing.T) {
	for _, five := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		for _, unread := range []bool{true, false} {
			h := slotHarness(t, 1024, 16, testConfig(0))
			h.putTo(1, five)
			h.putTo(2, disklog.Hot+disklog.Cold-five)
			h.putTo(3, disklog.Hot+disklog.Cold-five)
			if at := h.lastHeader(); unread {
				h.disk.StickyBad(at, at, sim.FailIO)
			} else {
				h.flipHeader(3, flip{6, 0x40})
			}
			h.putTo(4, disklog.Hot+disklog.Cold-five)
			h.putTo(5, five)
			h.flipHeader(5, flip{kindByte, 0x40})
			h.crashLanding()
			h.wantLost(5, 3, 5)
		}
	}
}

// LSN 2, in a lane that writes no more and behind a checkpoint, has its header rot. Nothing is missing, so a restart
// reports no LSN lost that was never written, wherever the log ends.
func TestAnOldRottenHeaderBehindACheckpointIsNoLoss(t *testing.T) {
	for name, tc := range map[string]struct {
		depth int
		flips func(next uint64) []flip
	}{
		"its LSN and kind, commit_depth 1":     {1, func(uint64) []flip { return []flip{{lsnByte + 1, 0xa8}, {kindByte, 0x40}} }},
		"its LSN and kind, commit_depth 8":     {8, func(uint64) []flip { return []flip{{lsnByte + 1, 0xa8}, {kindByte, 0x40}} }},
		"it names the end durable":             {1, func(next uint64) []flip { return []flip{{durableByte, 1 ^ byte(next-1)}} }},
		"it names the end durable, in a depth": {8, func(next uint64) []flip { return []flip{{durableByte, 1 ^ byte(next-1)}} }},
		"it reads the next LSN":                {1, func(next uint64) []flip { return []flip{{lsnByte, 2 ^ byte(next)}} }},
	} {
		t.Run(name, func(t *testing.T) {
			for end := uint64(7); end <= 14; end++ {
				cfg := testConfig(0)
				cfg.CommitDepth = tc.depth
				h := slotHarness(t, 1024, 16, cfg)
				h.put(disklog.Hot, h.chunkWrite(0, 0, 250, 1))
				h.putTo(2, disklog.Cold)
				h.put(disklog.Hot, h.chunkWrite(1, 0, 250, 3))
				h.put(disklog.Hot, h.chunkWrite(2, 0, 250, 4))
				h.checkpointRuns(nil, 0)
				h.put(disklog.Hot, h.chunkWrite(3, 0, 250, 6))
				h.put(disklog.Hot, h.chunkWrite(4, 0, 250, 7))
				h.putTo(end, disklog.Hot)
				end := h.acked()
				h.flipHeader(2, tc.flips(end+1)...)
				h.crashLanding()
				res := h.recover(disklog.ModeOpen)
				if lost := lostLSNs(res); res.err != nil || res.durable != end || slices.ContainsFunc(lost, func(l uint64) bool { return l != 2 }) {
					t.Errorf("the log ends at %d: err %v, lost %v, durable %d", end, res.err, lost, res.durable)
				}
			}
		})
	}
}

// LSN 4's header fills two blocks. With a bit of its LSN rotted it is lost, and torn by a power cut, however it lands,
// it is not.
func TestALastHeaderOfTwoBlocks(t *testing.T) {
	r := core.NewRand(4)
	for i := range 24 {
		h := slotHarness(t, 4096, 4, testConfig(1200))
		h.putTo(3, disklog.Hot)
		at := h.lastHeader() + 2
		h.submit(disklog.Hot, h.chunkWrite(9, 0, 1020, 9))
		if i%2 == 0 {
			h.run()
			if n := h.lastHeader(); n != at {
				t.Fatalf("the header lies at %d, want %d", n, at)
			}
			h.flipHeader(4, flip{lsnByte + i/3, 1 << (i % 8)})
			h.crashLanding()
			h.wantLost(4, 4)
			continue
		}
		h.stepWrites()
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
			return (lba != at+1 || s != i%8) && (s == 0 || r.Chance(3, 4))
		})
		h.wantLost(3)
	}
}
