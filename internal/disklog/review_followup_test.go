package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review of slotseed14: a log segment whose records all lie before the replay point, and whose
// header then fails its read, is quarantined as a damaged one is (TestQuarantinedSegmentsAreNeverReused),
// the store open: blocks 0 to 0 is the branch's new behaviour, which no test of it covers (main fails
// on the I/O error); blocks 0 to 1 is the follow-up, failing on main and on the branch alike, there at
// the quarantine scan's read of block 1, though the segment holds nothing past the replay point.
func TestReviewAnOldSegmentWithAnUnreadableHeadIsQuarantined(t *testing.T) {
	for _, last := range []uint32{0, 1} {
		t.Run(fmt.Sprintf("blocks 0 to %d", last), func(t *testing.T) { oldSegmentUnreadable(t, last) })
	}
}

func oldSegmentUnreadable(t *testing.T, last uint32) {
	r := core.NewRand(1)
	cfg := testConfig(4)
	cfg.MaxReplayBytes = 40 * core.BlockSize
	h := formatted(t, 4096*core.BlockSize, cfg)
	n := newNode(h, 0)
	lastLSN := map[uint32]uint64{}
	h.onEvent = func(ev disklog.Event) {
		n.onEvent(ev)
		if ev.Kind == disklog.Durable {
			lastLSN[ev.Segment] = ev.LSN
		}
	}
	for i := range 300 {
		h.submit(disklog.Hot, h.chunkWrite(uint32(r.Below(16)), 0, uint16(r.Range(1, 2)), uint64(i+1)))
		for {
			h.run()
			if !n.step() {
				break
			}
		}
	}
	used, named := h.usedSegments()
	replayLSN := h.readManifestAt(named).Indexes[0].ReplayLSN
	var old uint32
	for _, s := range used {
		if lastLSN[s] <= replayLSN {
			old = s
			break
		}
	}
	if old == 0 {
		t.Fatal("no segment wholly before the replay point")
	}
	h.disk.StickyBad(h.geo.LBA(old, 0), h.geo.LBA(old, last), sim.FailIO)
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		t.Fatalf("segment %d, all before the replay point, with blocks 0 to %d unreadable: %v", old, last, res.err)
	}
	if !slices.Contains(res.quarantined, old) {
		t.Fatalf("segment %d not quarantined: %v", old, res.quarantined)
	}
}
