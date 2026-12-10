package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A log segment whose records all lie before the replay point, and whose header then fails its
// read, is quarantined as a damaged one is (TestQuarantinedSegmentsAreNeverReused), and the store
// opens. Its block 1 failing too still fails recovery at the full scan's read
// (oldSegmentUnreadable(t, 1); phase-6 "Two bad head blocks of an old log segment quarantine it").
func TestAnOldSegmentWithAnUnreadableHeaderIsQuarantined(t *testing.T) {
	oldSegmentUnreadable(t, 0)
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
