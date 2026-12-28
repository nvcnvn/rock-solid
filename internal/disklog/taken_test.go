package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A decision shares its record, which holds no chunk write, with a Raft blob whose block rots. Each start hands the decision over, whatever restarts
// come first: the record is the log's last, which may never have landed, or a later one names it durable and it is lost. In the first case the next record
// has its LSN, and the decision comes right before it.
func TestADecisionBesideARottedBlobIsTaken(t *testing.T) {
	for _, vouched := range []bool{false, true} {
		h := formatted(t, gib, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 3))
		h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 2*core.BlockSize, 4))
		h.submit(disklog.Hot, disklog.Item{Entry: disklog.Entry{Kind: disklog.EntryDecision, Pool: 1, Length: 1, Interval: 4}})
		h.run()
		d := h.eventsOf(disklog.Durable)
		at := d[len(d)-1]
		if r := h.record(at); len(r.Entries) != 2 || r.Entries[1].Kind != disklog.EntryDecision {
			t.Fatalf("the last record holds %+v, want a blob and the decision", r.Entries)
		}
		if vouched {
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 5))
			h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 6))
		}
		blob := at.LBA + core.LBA(at.HeaderBlocks)
		h.disk.StickyBad(blob, blob, sim.DamageRead)
		h.crashLanding()
		for start := range 3 {
			res := h.reopen()
			i := slices.IndexFunc(res.taken, func(x disklog.TakenDecision) bool { return x.Entries[0].Interval == 4 })
			if i < 0 {
				t.Fatalf("a later record vouches for it %v: start %d does not take the decision", vouched, start+1)
			}
			if !vouched && start > 0 && res.takenAt[i] != at.LSN {
				t.Fatalf("start %d takes the decision before LSN %d, want %d", start+1, res.takenAt[i], at.LSN)
			}
			h.put(disklog.Hot, h.chunkWrite(3+uint32(start), 0, 1, 7))
			h.crashLanding()
		}
	}
}
