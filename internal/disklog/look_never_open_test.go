package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// fillLane writes to s until its lane's segment has no block left.
func (h *harness) fillLane(s disklog.Stream, name string, idx uint32) {
	h.t.Helper()
	for {
		h.put(s, h.chunkWrite(idx, 0, 1, 1))
		for _, v := range h.log.Lanes(nil) {
			if v.Name != name {
				continue
			}
			if v.RoomLeft == 0 {
				return
			}
			h.put(s, h.chunkWrite(idx, 0, uint16(min(v.RoomLeft-1, 200)), 1))
			if v.RoomLeft <= 201 {
				return
			}
		}
	}
}

// A disk with the reserve alone free is started after a power cut that landed a round that opened a segment, and not the one before it. No lane has
// a block left. The log is open all the same, as without a second look: nothing of it waits for one.
func TestALogWithTheReserveAloneFreeAndNoLaneWithRoomOpens(t *testing.T) {
	cfg := testConfig(0)
	cfg.NoReserve, cfg.Reserve, cfg.CommitDepth = false, 21, 2
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.fillLane(disklog.Hot, "hot", 1)
	h.fillLane(disklog.Cold, "cold", 2)
	acked := h.log.DurableLSN()
	h.submitCopy(h.copyItem(0, 4, h.geo.LBA(1, 2), 1)) // the cleaner's, which may open a segment of the reserve
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: h.acked()}}); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	var landed []core.LBA // the manifest's round, not the cleaner's before it
	for _, p := range slices.Clone(h.pending) {
		if p.act.Kind == core.ActDiskWrite && p.act.LBA >= h.geo.LBA(4, 0) {
			for b := range core.LBA(p.act.Len / core.BlockSize) {
				landed = append(landed, p.act.LBA+b)
			}
		}
	}
	if len(landed) == 0 {
		t.Fatal("no manifest is in flight")
	}
	for i := 0; i < len(h.pending); i++ {
		if h.pending[i].act.Kind == core.ActDiskWrite {
			h.step(i)
			i = -1
		}
	}
	h.crashLanding(landed...)
	for start := range 3 {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || res.opened < acked {
			t.Fatalf("start %d: %v", start, res)
		}
		h.run()
		if !h.log.IsOpen() {
			t.Errorf("start %d: the log never opens: %d segments free, reserve %d, %d looks and %d I/Os in flight", start, h.log.FreeSegments(), cfg.Reserve, len(h.looks), len(h.pending))
		}
		h.crashLanding()
	}
}
