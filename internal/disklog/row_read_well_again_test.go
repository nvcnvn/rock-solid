package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A Raft round fails its read at one start, which halts its replica, and a checkpoint pins the log before the round. The block
// reads well at the next start, and the shard then reports the round dead, as a removed replica's is. Until a manifest moves the replay
// floor past the round every start still replays it, so the cleaner leaves its segment, and the disk opens.
func TestTheCleanerLeavesTheSegmentOfARoundThatReadWellAgain(t *testing.T) {
	h := slotHarness(t, 64, 16, testConfig(16))
	h.poolBytes, h.hostsRaft = 6<<20, true
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 1))
	at := placesOf(h)
	seg := uint32(at[2] / core.LBA(h.geo.SegmentBlocks))
	h.crashLanding()
	heal := h.failReads(at[2] + 1)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) {
		t.Fatalf("start 1: %v; want 2 lost", res)
	}
	h.log.Recount(nil)
	checkpointAt(t, h, h.log.DurableLSN(), disklog.CheckpointIndex{Owner: 9, ReplayLSN: 1})
	for i := range uint32(5) { // the hot lane leaves the round's segment
		h.put(disklog.Hot, h.chunkWrite(20+i, 0, 12, 20))
	}
	h.crashLanding()
	heal()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || len(res.lostRecords) != 0 || !slices.Contains(res.lsns(), 2) {
		t.Fatalf("start 2: %v; want 2 replayed", res)
	}
	h.log.Recount(nil)
	if err := h.log.RaftBlobsDead([]disklog.BlobRef{{Segment: seg, Block: 1, LSN: 2}}); err != nil {
		t.Fatal(err)
	}
	if u, _ := h.log.Usage(seg); u.Live != 0 || h.log.ReplayFloor() != 1 {
		t.Fatalf("segment %d %+v, replay floor %d; want it empty, and LSN 2 past the floor", seg, u, h.log.ReplayFloor())
	}
	if h.log.Cleanable(seg) {
		t.Errorf("segment %d is the cleaner's while a start still replays LSN 2 there", seg)
		if err := h.log.Free(&h.ctx, seg, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
	}
	for i := uint32(0); h.log.FreeSegments() > 2; i++ {
		h.put(disklog.Hot, h.chunkWrite(30+i, 0, 12, uint64(30+i)))
	}
	h.crashLanding()
	for start := 3; start <= 4; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil {
			t.Errorf("start %d: %v; want it open", start, res)
		}
		h.crashLanding()
	}
}
