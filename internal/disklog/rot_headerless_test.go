package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Rounds 21 and 22 go out together (commit_depth 2): 21 ends segment 1 at 125-127, 22 opens segment 2 at
// 129-131 and names 20 durable. 21's chunk block at 126 does not land, nor 22's segment header: 21 is a torn
// round in flight that no header vouches for, and must be dropped with 22, however much of 22 landed; at the
// next start too, when the mark over 22 still names 20 durable.
func TestATornRoundBesideAHeaderlessRoundIsDroppedAtEveryStart(t *testing.T) {
	for _, lands := range [][]core.LBA{{125, 127, 129, 130, 131}, {125, 127, 129}, {125, 129, 130, 131}, {125, 129}} {
		t.Run(fmt.Sprint(lands), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := formatted(t, gib, cfg)
			h.twoBlockWrites(20)
			h.submit(disklog.Hot, h.chunkWrite(20, 0, 2, 21))
			h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
			h.wantTrace("write 125+3 io144", "fsync io145", "write 128+4 io146")
			h.stepWrites()
			h.crashLanding(lands...)
			place := disklog.Place{LogID: h.logID, Seq: h.segmentSeq(1) + 1, Offset: 1}
			if hdr, err := disklog.DecodeHeader(h.read(129, 3), place, 63, nil); err != nil || hdr.Record.LSN != 22 || hdr.Record.Durable != 20 {
				t.Fatalf("header at 129: %+v %v", hdr.Record, err)
			}
			res := h.recover(disklog.ModeOpen)
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 20))
			h.crashLanding()
			h.wantLSNs(h.reopen(), lsnRange(1, 20))
		})
	}
}

// commit_depth 1: round 22 goes out only once 21 is durable, so a header of 22 names 21 durable even when
// 22's data never landed; 21's chunk block rotted since and 21 replays.
func TestAHeaderlessRoundWhoseDataNeverLandedVouchesForARottedRecord(t *testing.T) {
	h := formatted(t, gib, testConfig(0))
	h.twoBlockWrites(21)
	h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
	h.step(0)
	h.disk.StickyBad(126, 126, sim.DamageRead)
	h.crashLanding(129)
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatal(res.err)
	}
	h.wantLSNs(res, lsnRange(1, 21))
}

// A power cut during the read of the reopened segment, at its every read: the start begins again and keeps 21.
func TestAPowerCutAtEachReadOfAReopenedSegmentKeepsARottedRecord(t *testing.T) {
	for k := range 3 {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			h := formatted(t, gib, testConfig(0))
			h.twoBlockWrites(21)
			h.submit(disklog.Hot, h.chunkWrite(21, 0, 2, 22))
			h.step(0)
			h.disk.StickyBad(126, 126, sim.DamageRead)
			h.crashLanding(129, 130, 131)
			seen, crashed := 0, false
			res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
				if crashed || a.Kind != core.ActDiskRead && a.Kind != core.ActDiskWrite || a.LBA < 128 || a.LBA >= 192 {
					return false
				}
				if seen == k {
					crashed = true
					h.crashLanding()
					return true
				}
				seen++
				return false
			})
			if !crashed {
				t.Fatalf("only %d reads or writes of segment 2", seen)
			}
			if res.err != nil {
				t.Fatal(res.err)
			}
			h.wantLSNs(res, lsnRange(1, 21))
		})
	}
}
