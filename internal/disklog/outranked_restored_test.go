package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Two rounds that were in flight together lie behind the cold lane's last record. One start reads zeros for both, and writes zeros over the first. A checkpoint
// replays from that start's own record, and the write acknowledged next has the LSN of the second round. Where a later start misreads that write, it says so or
// refuses the disk: the round does not stand in for it.
func TestARoundAStartDidNotSeeDoesNotStandInForAWriteBehindTheReplayPoint(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"zeros", "damaged", "fails", "well"} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		own := h.acked() + 1
		h.submit(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
		h.submit(disklog.Cold, h.chunkWrite(5, 0, 1, 5))
		h.run()
		rounds := h.eventsOf(disklog.Durable)
		h.crashLanding()
		h.wrong = map[core.LBA][]byte{}
		for _, ev := range rounds[len(rounds)-2:] {
			h.misreads(ev.LBA, "zeros", nil)
		}
		if one := h.recover(disklog.ModeOpen); one.err != nil || one.holds(5) || h.acked() != own {
			t.Fatalf("setup: %v, at LSN %d, want %d", one, h.acked(), own)
		}
		clear(h.wrong)
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: own}}); err != nil {
			t.Fatal(err)
		}
		h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 20))
		evs := h.eventsOf(disklog.Durable)
		write := evs[len(evs)-1]
		if write.LSN != own+1 {
			t.Fatalf("setup: the write has LSN %d, want %d", write.LSN, own+1)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		h.log.NameNewest()
		h.put(disklog.Hot, h.chunkWrite(21, 0, 1, 9)) // names the manifest
		h.crashLanding()
		h.failReads(h.misreads(write.LBA, how, nil)...)
		res := h.recover(disklog.ModeOpen)
		said := res.err != nil || slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return l.LSN == write.LSN })
		if how == "well" && (res.err != nil || res.lastVersion(5) != 20) || !said && res.lastVersion(5) != 20 {
			t.Errorf("the write reads %s: chunk 5 is at version %d, want 20 or a word of its loss: %v", how, res.lastVersion(5), res)
		}
	}
}

// Two starts give their own records one LSN, the first in a segment it opens and the second, which misreads that segment, behind the hot lane's last record. The
// next start frees the segment. Rot in the header of a free segment then loses nothing, and every later start opens.
func TestRotInASegmentFreedOfAStartsOwnRecordIsNoDamage(t *testing.T) {
	t.Parallel()
	met := false
	for checkpoints := 60; checkpoints <= 64; checkpoints++ { // One of them leaves the metadata lane one block, which the first start's record takes.
		h := slotHarness(t, 64, 40, testConfig(0))
		h.byLog = true
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		for range checkpoints {
			h.checkpointAll()
		}
		hot := h.laneOpen("hot")
		h.wrong = map[core.LBA][]byte{}
		for range 2 {
			h.crashLanding()
			h.misreads(h.geo.LBA(hot, 0), "zeros", nil)
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				t.Fatalf("setup: %v", res)
			}
		}
		opened := h.laneOpen("hot")
		if opened == 0 {
			continue
		}
		h.crashLanding()
		clear(h.wrong)
		h.misreads(h.geo.LBA(opened, 0), "zeros", nil)
		h.misreads(h.geo.LBA(opened, 1), "zeros", nil)
		if two := h.recover(disklog.ModeOpen); two.err != nil || h.laneOpen("hot") != hot {
			t.Fatalf("setup: %v, hot in segment %d, want %d", two, h.laneOpen("hot"), hot)
		}
		h.crashLanding()
		clear(h.wrong)
		three := h.recover(disklog.ModeOpen)
		if u, _ := h.log.Usage(opened); three.err != nil || u.State != disklog.SegmentFree {
			t.Fatalf("setup: %v, segment %d is %+v, want it free", three, opened, u)
		}
		met = true
		h.put(disklog.Hot, h.chunkWrite(10, 0, 1, 10))
		h.crashLanding()
		h.misreads(h.geo.LBA(opened, 0), "damaged", nil)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(10) {
			t.Errorf("the header of a free segment rots: %v", res)
		}
	}
	if !met {
		t.Fatal("setup: no start opened a segment for its own record")
	}
}
