package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The newest acknowledged writes, several, opened a segment. One start got zeros for its first two blocks, opened without them, and gave their LSNs to
// its own record and to new writes, of the chunk the last of the old ones wrote. Every later start opens the disk: with the newest write acknowledged
// since, never one from before over it, and with each of the old ones said to be lost until a checkpoint, and not there after.
func TestADiskOpensPastSeveralWritesThatAStartDidNotSee(t *testing.T) {
	t.Parallel()
	for i := range 3 * 4 * 5 * 3 * 2 {
		behindOutranked(t, 1+i%3, uint32(1+i/3%4), uint32(i/12%5), i/60%3, 4*(i/180)+1)
	}
	t.Run("caught", func(t *testing.T) {
		if s := unseenWrites(t, 1, 2, 1, 1, 1, disklog.TrustsBehind); s == "" {
			t.Error("a start that takes what lies behind such a record for the log's opens the disk too")
		}
	})
}

func behindOutranked(t *testing.T, depth int, old, since uint32, how, starts int) {
	name := []string{"in the lane of the later ones", "in another lane", "with a start's own record between"}[how]
	t.Run(fmt.Sprintf("commit_depth %d, %d unseen %s, %d since, a checkpoint after start %d", depth, old, name, since, starts), func(t *testing.T) {
		if s := unseenWrites(t, depth, old, since, how, starts, nil); s != "" {
			t.Error(s)
		}
	})
}

func unseenWrites(t *testing.T, depth int, old, since uint32, how, starts int, plant func(*disklog.Recovery)) string {
	t.Helper()
	live, lane, blocks := disklog.Hot, disklog.Hot, uint16(200) // the first unseen fits no more in the lane's segment, which the later writes go on in
	if how == 1 {
		lane, blocks = disklog.Cold, 1
	}
	cfg := testConfig(0)
	cfg.CommitDepth = depth
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.byLog = true
	for v := range uint32(5) {
		h.put(live, h.chunkWrite(1+v, 0, 200, 1))
	}
	h.put(live, h.chunkWrite(6, 0, 1, 1))
	for v := range old {
		if v == 1 && how == 2 {
			h.crashLanding()
			h.reopen()
		}
		h.put(lane, h.chunkWrite(10+v, 0, blocks, 1))
	}
	at := h.geo.LBA(h.laneOpen([]string{"hot", "cold"}[lane]), 0)
	h.crashLanding()
	h.wrong = map[core.LBA][]byte{at: make([]byte, core.BlockSize), at + 1: make([]byte, core.BlockSize)}
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(10) {
		t.Fatalf("setup: the start sees the writes: %v", res)
	}
	was, last, version := h.acked(), 10+old-1, uint64(0)
	write := func() {
		version = max(version+1, 100)
		h.put(live, h.chunkWrite(last, 0, 1, version))
	}
	for range since {
		write()
	}
	if h.acked() != was+uint64(since) {
		t.Fatalf("setup: LSN %d is acknowledged, want %d", h.acked(), was+uint64(since))
	}
	clear(h.wrong)
	h.plant = plant
	for start := range starts + 1 {
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			return fmt.Sprintf("start %d refuses the disk: %v", start+1, res)
		}
		if got := res.lastVersion(last); got != version && start < starts {
			return fmt.Sprintf("start %d: version %d is replayed last, want %d, the newest acknowledged: %v", start+1, got, version, res)
		}
		for v := range old {
			lost := slices.ContainsFunc(res.outranked, func(l disklog.LostRecord) bool {
				return slices.ContainsFunc(l.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(10+v) && e.Version == 1 })
			})
			if lost != (start < starts) {
				return fmt.Sprintf("start %d: old write %d is said to be lost: %v: %v, outranked %v", start+1, v, lost, res, lsnsOf(res.outranked))
			}
		}
		if write(); start == starts-1 {
			h.checkpointAll()
			h.put(disklog.Cold, h.chunkWrite(50, 0, 1, 1)) // opens a segment, which names the checkpoint
			for h.named() != h.log.Manifest() {
				h.put(live, h.chunkWrite(51, 0, 200, 1))
			}
		}
	}
	return ""
}

// One start gets zeros for the heads of two segments in use, and its own record opens the first of them again, behind the second in the lane. The second
// holds acknowledged writes, of which only the oldest knows less than that record (one was in flight with it), or the record of another start, with the
// same LSN. Every later start opens the disk with each write acknowledged since, and says what it finds of the others in the second is lost.
func TestADiskOpensWhereAStartsRecordComesBehindASegmentItDidNotSee(t *testing.T) {
	t.Parallel()
	for i := range 4 * 3 {
		old, since := uint32(i%4), uint32(i/4)
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 64, 24, cfg)
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 62, 1)) // the lane's segment is full
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 40, 1))
		if old > 0 {
			h.submit(disklog.Hot, h.chunkWrite(10, 0, 40, 1))
			h.run()
			for v := uint32(1); v < old; v++ {
				h.put(disklog.Hot, h.chunkWrite(10+v, 0, 1, 1))
			}
			h.crashLanding()
		} else {
			h.stepWrites()
			head := h.geo.LBA(h.laneOpen("hot"), 0)
			h.disk.CrashSectors(func(_ int, l core.LBA, _ int) bool { return l != head }) // the start's record goes to another segment than such a round
			h.reopen()
			h.crashLanding()
		}
		first, second := h.geo.LBA(2, 0), h.geo.LBA(3, 0)
		zeros := make([]byte, core.BlockSize)
		h.wrong = map[core.LBA][]byte{first: zeros, first + 1: zeros, second: zeros, second + 1: zeros}
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(10) || h.laneOpen("hot") != 2 || len(h.disk.Durable(second+1)) == 0 {
			t.Fatalf("setup: %d unseen: %v, hot in segment %d, want 2", old, res, h.laneOpen("hot"))
		}
		for v := range since {
			h.put(disklog.Hot, h.chunkWrite(20+v, 0, 1, 1))
		}
		clear(h.wrong)
		for start := range uint32(2) {
			h.crashLanding()
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || !res.holds(1) || len(res.outranked) != int(old) {
				t.Fatalf("%d unseen, %d since, start %d: %v, outranked %v", old, since, start+1, res, lsnsOf(res.outranked))
			}
			for v := range since {
				if !res.holds(20 + v) {
					t.Errorf("%d unseen, start %d: write %d of %d since is gone: %v", old, start+1, v, since, res)
				}
			}
			for v := range old {
				if res.holds(10 + v) {
					t.Errorf("%d since, start %d: write %d of %d from before is back: %v", since, start+1, v, old, res)
				}
			}
		}
	}
}
