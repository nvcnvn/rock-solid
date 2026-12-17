package disklog_test

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// earlierHeader is the header an earlier use of segment s left, as a drive that drops the block of the
// newer header's write keeps it.
func (h *harness) earlierHeader(s uint32) []byte {
	h.t.Helper()
	hd := h.segmentHeader(s)
	hd.Seq, hd.Manifest = 1, disklog.ManifestPos{}
	b, err := disklog.AppendSegmentHeader(nil, hd)
	if err != nil {
		h.t.Fatal(err)
	}
	return b
}

// coldRounds acknowledges n rounds of the cold lane.
func (h *harness) coldRounds(n int) {
	h.t.Helper()
	for i := range uint32(n) {
		h.submit(disklog.Cold, h.write(7+i, 1, 7))
		h.run()
	}
}

// wantKeptOrRefused recovers a log acknowledged up to acked and fails unless every round is there, the open
// is refused, or at most commit_depth rounds are gone with a report.
func (h *harness) wantKeptOrRefused(acked uint64) {
	h.t.Helper()
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.durable >= acked {
		return
	}
	if res.headerless == 0 || acked-res.durable > uint64(h.cfg.CommitDepth) {
		h.t.Errorf("opened at LSN %d of %d acknowledged at commit_depth %d, reporting LSN %d dropped under no header", res.durable, acked, h.cfg.CommitDepth, res.headerless)
	}
}

// The loaded manifest lists the segment as used, at the sequence the record in its block 1 carries, and the
// first block holds the header of an earlier use: rounds acknowledged there since the manifest are corruption,
// as under zeros or chunk data.
func TestRoundsOfAListedSegmentUnderAnEarlierHeaderAreCorruption(t *testing.T) {
	for _, noSlots := range []bool{false, true} {
		for _, blocks := range []uint16{1, 1010} {
			t.Run(fmt.Sprintf("NoSlots %v, a first record of %d blocks", noSlots, blocks), func(t *testing.T) {
				cfg := testConfig(1024)
				cfg.NoSlots = noSlots
				h := slotHarness(t, 4096, 8, cfg)
				h.submit(disklog.Hot, h.write(1, 1, 1))
				h.run()
				h.submit(disklog.Cold, h.write(7, blocks, 7))
				h.run()
				if ds := h.eventsOf(disklog.Durable); (ds[len(ds)-1].HeaderBlocks > 1) != (blocks > 1) {
					t.Fatalf("a record of %d blocks has a header of %d", blocks, ds[len(ds)-1].HeaderBlocks)
				}
				h.checkpointRuns(nil, 0)
				h.nameManifest()
				h.coldRounds(40)
				h.disk.Put(h.geo.LBA(2, 0), h.earlierHeader(2))
				h.wantKeptOrRefused(h.log.DurableLSN())
			})
		}
	}
}

// Block 1 holds the record an earlier recovery dropped and marked in doubt, with rounds acknowledged behind
// it: once the header in front of it is gone, they are corruption too.
func TestRoundsBehindADoubtMarkUnderNoHeaderAreCorruption(t *testing.T) {
	for _, noSlots := range []bool{false, true} {
		for _, first := range []string{"zeros", "an earlier header"} {
			t.Run(fmt.Sprintf("%s, NoSlots %v", first, noSlots), func(t *testing.T) {
				cfg := testConfig(0)
				cfg.NoSlots = noSlots
				h := slotHarness(t, 4096, 8, cfg)
				h.submit(disklog.Hot, h.write(1, 1, 1))
				h.run()
				h.checkpointRuns(nil, 0)
				h.nameManifest()
				h.submit(disklog.Cold, h.write(7, 2, 7))
				seg := uint32(uint64(h.pending[0].act.LBA) / uint64(h.geo.SegmentBlocks))
				h.step(0)
				// The second data block of the round in flight does not land.
				h.crashLanding(h.geo.LBA(seg, 0), h.geo.LBA(seg, 1), h.geo.LBA(seg, 2))
				if res := h.reopen(); len(res.doubted) != 1 {
					t.Fatalf("%d writes in doubt, want the one cut", len(res.doubted))
				}
				h.coldRounds(40)
				b := make([]byte, core.BlockSize)
				if first != "zeros" {
					b = h.earlierHeader(seg)
				}
				h.disk.Put(h.geo.LBA(seg, 0), b)
				h.wantKeptOrRefused(h.log.DurableLSN())
			})
		}
	}
}
