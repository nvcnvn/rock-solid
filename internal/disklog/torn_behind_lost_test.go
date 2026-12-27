package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 1. LSN 2, the newest acknowledged record, a write or a Raft round, has one bad block, its header or its data, and a power cut
// takes the round after it: its header lands and its data does not. Only that header says that LSN 2 was durable. The disk opens with LSN 2 lost, or,
// where its header reads and a write's block does not, with that write kept or in doubt, and so does each later start, also behind a record it takes in between.
func TestATornRoundBehindABadNewestRecordLeavesADiskThatOpens(t *testing.T) {
	item := func(h *harness, kind string, i uint32) disklog.Item {
		if kind == "write" {
			return h.chunkWrite(i, 0, 1, uint64(i+1))
		}
		return h.blob(disklog.BlobRaftEntries, 9, 100, uint64(i))
	}
	for _, two := range []string{"write", "round"} {
		for _, bad := range []core.LBA{0, 1} {
			for _, three := range []string{"write", "round"} {
				for _, serves := range []bool{false, true} {
					h := slotHarness(t, 64, 12, testConfig(8))
					h.hostsRaft = bad == 1 // a disk with replicas opens past no record lost with its header
					h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
					h.put(disklog.Hot, item(h, two, 1))
					at := placesOf(h)[2]
					h.cutRound(item(h, three, 2), func(block core.LBA, _ int) bool { return block == 0 })
					h.failReads(at + bad)
					acked, kept := uint64(2), two == "write" && bad == 1
					for start := 1; start <= 4; start++ {
						res := h.recover(disklog.ModeOpen)
						ok := res.err == nil && res.durable == acked && slices.Equal(lostLSNs(res), []uint64{2})
						if kept {
							ok = res.err == nil && len(res.lostRecords) == 0 && res.says('d', 1) != ""
						}
						if !ok {
							t.Errorf("LSN 2 a %s, its block %d bad, before a torn %s, serves %v: start %d: %v; want LSN 2 accounted for up to %d", two, bad, three, serves, start, res, acked)
							break
						}
						if serves {
							h.put(disklog.Hot, h.chunkWrite(uint32(10+start), 0, 1, 9))
							acked++
						}
						h.crashLanding()
					}
				}
			}
		}
	}
}
