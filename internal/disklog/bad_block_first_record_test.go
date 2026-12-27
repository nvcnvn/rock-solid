package disklog_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// failTimes fails the first n reads that take in block bad, or all of them for n < 0, and counts them.
func (h *harness) failTimes(bad core.LBA, n int) (failed *int) {
	failed = new(int)
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= bad && bad < a.LBA+core.LBA(a.Len/core.BlockSize) && (n < 0 || *failed < n) {
			*failed++
			return core.DiskIO
		}
		return core.DiskOK
	}
	return failed
}

func silent(res *recovered, acked uint64) bool {
	return res.err == nil && res.durable < acked && res.headerless == 0 && len(res.lostRecords) == 0 && len(res.doubted) == 0 && len(res.slotHeads) == 0
}

// Rounds are acknowledged in a segment opened since the manifest, whose first record has a header of two blocks. The drive has kept an
// earlier header (or zeros) where the segment's own was written, so only the record in block 1 says that the segment is in use, and a
// block near it fails its reads, for good or for a while. The start may refuse, or open and say what it dropped, but not open without the
// rounds and say nothing. A block that reads well in the end makes no difference to what the start does.
func TestAReopenedSegmentBehindABadBlockIsNotForgotten(t *testing.T) {
	for _, first := range []string{"zeros", "an earlier header"} {
		for _, bad := range []uint32{2, 3, 200} {
			for _, rounds := range []int{0, 1, 40} {
				var well *recovered
				for _, times := range []int{0, 2, -1} {
					name := fmt.Sprintf("%s, block %d fails %d reads, %d rounds more", first, bad, times, rounds)
					h := slotHarness(t, 4096, 8, testConfig(1024))
					h.put(disklog.Hot, h.write(1, 1, 1))
					h.checkpointRuns(nil, 0)
					h.nameManifest()
					h.submit(disklog.Cold, h.write(7, 1010, 7))
					seg := uint32(uint64(h.pending[0].act.LBA) / uint64(h.geo.SegmentBlocks))
					h.run()
					h.coldRounds(rounds)
					acked := h.log.DurableLSN()
					h.crashLanding()
					b := make([]byte, core.BlockSize)
					if first != "zeros" {
						b = h.earlierHeader(seg)
					}
					h.disk.Put(h.geo.LBA(seg, 0), b)
					h.failTimes(h.geo.LBA(seg, bad), times)
					res := h.recover(disklog.ModeOpen)
					if silent(res, acked) {
						t.Errorf("%s: opened at LSN %d of %d acknowledged and said nothing", name, res.durable, acked)
					}
					var unread *disklog.UnreadError
					switch {
					case times == 0:
						well = res
					case times < 0 && bad == 2:
						if !errors.As(res.err, &unread) || unread.LBA != h.geo.LBA(seg, bad) {
							t.Errorf("%s: %v; want the start to name that block", name, res)
						}
					case (res.err == nil) != (well.err == nil) || res.durable != well.durable || res.headerless != well.headerless:
						t.Errorf("%s: %v; want %v, as where all reads well", name, res, well)
					}
				}
			}
		}
	}
}

// The same where the loaded manifest lists the segment as used, at the sequence of the record in block 1.
func TestAListedSegmentBehindABadBlockIsNotForgotten(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(1024))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Cold, h.write(7, 1010, 7))
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	h.coldRounds(40)
	acked := h.log.DurableLSN()
	h.crashLanding()
	h.disk.Put(h.geo.LBA(2, 0), h.earlierHeader(2))
	h.failTimes(h.geo.LBA(2, 2), -1)
	if res := h.recover(disklog.ModeOpen); silent(res, acked) {
		t.Errorf("opened at LSN %d of %d acknowledged and said nothing", res.durable, acked)
	}
}

// The segment held slots, was freed, and opened again for a round that is acknowledged. The drive dropped its header, over chunk data or
// over the zeros of the segment's TRIM, and a block near it fails its reads. The start may refuse, or open and name the segment, whose slots the
// caller's index then does not find, but not open without the round and say nothing. The record's header is of two blocks, 1 and 2.
func TestASlotSegmentOpenedAgainBehindABadBlockIsNotForgotten(t *testing.T) {
	for _, listed := range []bool{true, false} {
		for _, zeros := range []bool{false, true} {
			h := slotHarness(t, 4096, 8, testConfig(1024))
			h.put(disklog.Hot, h.write(1, 1, 1))
			h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
			if listed {
				h.checkpointRuns(nil, 0)
				h.nameManifest()
			}
			if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.put(disklog.Hot, h.write(3, 1, 3))
			var opened uint32
			for i := uint32(0); opened != 2 && i < 40; i++ {
				k := h.submit(disklog.Cold, h.write(10+i, 1010, uint64(100+i)))
				h.run()
				opened = h.durableOf(k).Segment
			}
			acked := h.log.DurableLSN()
			h.crashLanding()
			if opened != 2 {
				t.Fatalf("the last write went to segment %d; want 2, which held the slot", opened)
			}
			was := chunkData(2, 2)[:core.BlockSize]
			if zeros {
				was = make([]byte, core.BlockSize)
			}
			h.disk.Put(h.geo.LBA(2, 0), was)
			im := h.image(nil)
			for bad := range core.LBA(5) {
				for _, times := range []int{1, 2, 3, -1} {
					h.load(im)
					h.failTimes(h.geo.LBA(2, 0)+bad, times)
					if res := h.recover(disklog.ModeOpen); silent(res, acked) {
						t.Errorf("listed %v, zeros %v, block %d fails %d reads: opened at LSN %d of %d acknowledged and said nothing", listed, zeros, bad, times, res.durable, acked)
					}
				}
			}
		}
	}
}

// The header at block 1 of a segment under its own sound header is read by replay itself: a bad block in it costs that record alone, and
// nothing when it reads well before replay gives up on it.
func TestABadBlockInTheFirstHeaderOfASoundSegmentIsLeftToReplay(t *testing.T) {
	for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		for _, times := range []int{2, -1} {
			h := slotHarness(t, 4096, 8, testConfig(1024))
			h.put(lane, h.write(7, 1010, 7))
			for i := range uint32(3) {
				h.put(lane, h.write(8+i, 1, uint64(8+i)))
			}
			at := placesOf(h)
			h.crashLanding()
			var lost []uint64
			if h.failTimes(at[1]+1, times); times < 0 {
				lost = []uint64{1}
			}
			startsLosing(t, h, 3, 4, lost...)
		}
	}
}

// A power cut lands the first record of a segment and not its header, so the start reads that segment in full, and a block there fails its reads.
// In the record's data, or past the block where it ends, it hides nothing that was acknowledged, and the disk opens at every start. Where the
// record ends it may hide one, and the start names it; beside a lost record too, as no later start could tell.
func TestABadBlockInASegmentReadInFullCostsWhatItMayHide(t *testing.T) {
	for _, c := range []struct {
		name  string
		bad   core.LBA // from the record's header; the record ends before 3
		lost  bool
		hides bool
	}{
		{name: "the record's data", bad: 2},
		{name: "past the end", bad: 4},
		{name: "far past the end", bad: 199},
		{name: "in the last read of the segment", bad: 4090},
		{name: "the end", bad: 3, hides: true},
		{name: "far past the end, beside a lost record", bad: 199, lost: true},
		{name: "the end, beside a lost record", bad: 3, lost: true, hides: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			for i := uint32(1); i <= 3; i++ {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
			}
			at := placesOf(h)
			h.submit(disklog.Cold, h.chunkWrite(4, 0, 2, 4))
			head := h.pending[0].act.LBA + 1
			h.stepWrites()
			h.crashLanding(head, head+1, head+2)
			bad := []core.LBA{head + c.bad}
			var lost []uint64
			if c.lost {
				bad, lost = append(bad, at[2]), []uint64{2}
			}
			h.failReads(bad...)
			if !c.hides {
				startsLosing(t, h, 3, 3, lost...)
				return
			}
			for start := 1; start <= 3; start++ {
				wantUnread(t, h, head+c.bad)
				h.crashLanding()
			}
		})
	}
}

func wantUnread(t *testing.T, h *harness, bad core.LBA) {
	t.Helper()
	var unread *disklog.UnreadError
	if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &unread) || unread.LBA != bad {
		t.Fatalf("%v; want block %d named", res, bad)
	}
}

// Three rounds are acknowledged in a segment whose header the drive dropped. The place where one ends takes in the next while one is there, also
// where the drive dropped the middle one or its header rotted, so a bad block right behind the last may hide a fourth, and is named.
func TestABadBlockBehindTheLastOfSeveralRecordsReadInFullIsNamed(t *testing.T) {
	for _, c := range []string{"all there", "the second dropped", "the second rotted, the third bad", "the second's magic rotted, the third bad"} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.coldRounds(3)
		at := placesOf(h)
		h.crashLanding()
		zero := make([]byte, core.BlockSize)
		h.disk.Put(at[2]-1, zero)
		bad := at[4] + 2
		switch c {
		case "the second dropped":
			h.disk.Put(at[3], zero)
			h.disk.Put(at[3]+1, zero)
		case "the second rotted, the third bad":
			disklogtest.RotHeader(h.disk, at[3], 40, 1)
			bad = at[4]
		case "the second's magic rotted, the third bad":
			disklogtest.RotHeader(h.disk, at[3], 0, 1)
			bad = at[4]
		}
		h.failReads(bad)
		wantUnread(t, h, bad)
	}
}

// A chunk of zeros lies in a slot, its record is the newest, and a block of the slot fails its reads. The start does not take the zeros it
// puts in place of that block for the data: the write goes in doubt, as one whose data reads as anything else does.
func TestABadBlockOfAZeroChunkInASlotPutsItInDoubt(t *testing.T) {
	for _, zeros := range []bool{false, true} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		data := chunkData(2, 2)
		if zeros {
			clear(data)
		}
		h.put(disklog.Hot, h.whole(2, 2, data))
		h.crashLanding()
		h.failReads(h.geo.SlotLBA(2, 0) + 9)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 1 || len(res.doubted) != 1 {
			t.Errorf("zeros %v: %v; want LSN 2 in doubt", zeros, res)
		}
	}
}

// A flush that fails with nothing written before it names no block.
func TestAFailedLastFlushThatWroteNothingNamesNoBlock(t *testing.T) {
	h := slotHarness(t, 64, 12, testConfig(8)) // no segment is open, so no lane has an end to write over
	h.crashLanding()
	flushes := 0
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskFsync {
			if flushes++; flushes == 2 {
				return core.DiskIO
			}
		}
		return core.DiskOK
	}
	var unread *disklog.UnreadError
	if res := h.recover(disklog.ModeOpen); res.err == nil || errors.As(res.err, &unread) || flushes != 2 {
		t.Fatalf("%v after %d flushes; want the disk's error alone", res, flushes)
	}
}

// A Raft round is lost before a write is, and a free block fails its reads: the start gives the block the write's LSN. A dead header naming the
// round, whose owner halts for as long as it is lost, would stand for another record.
func TestABadFreeBlockIsNotGivenTheLSNOfARoundLostBeforeTheWrite(t *testing.T) {
	h := slotHarness(t, 64, 12, testConfig(8))
	h.hostsRaft = true
	round := func(seed uint64) disklog.Item { return h.blob(disklog.BlobRaftEntries, 9, 100, seed) }
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.put(disklog.Hot, round(2))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 3))
	h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
	h.submit(disklog.Hot, round(4))
	h.run()
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 5))
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 6))
	at := placesOf(h)
	h.crashLanding()
	h.disk.FlipBit(at[2]+1, 7, 1)
	h.disk.FlipBit(at[4]+2, 7, 1)
	h.failReads(at[5] + 2)
	startsLosing(t, h, 4, 6, 2, 4)
}

// Rounds, some with a header of two blocks, are acknowledged in segments opened at random times around a checkpoint. Then the drive has kept
// what lay before the header of some, a block near their first record fails its reads, for a while or for good, and power may be cut again
// at every start. No start forgets an acknowledged round and says nothing.
func TestSegmentsWithoutTheirHeaderBesideABadBlockForgetNothing(t *testing.T) {
	var opened, refused, reported int
	seeds.Run(t, 1, 60, func(seed uint64) {
		r := core.NewRand(sim.Salted(seed))
		cfg := testConfig(1024)
		cfg.CommitDepth = int(r.Range(1, 4))
		h := slotHarness(t, 1024<<r.Below(2), 16, cfg)
		defer h.sayStarts()
		h.put(disklog.Hot, h.write(1, 1, 1))
		used := func() map[uint32]bool {
			in := map[uint32]bool{}
			for s := range h.geo.SegmentCount {
				if u, _ := h.log.Usage(s); s > 0 && u.State == disklog.SegmentUsed {
					in[s] = true
				}
			}
			return in
		}
		rounds := func() {
			for range r.Range(1, 6) {
				n := uint16(r.Range(1, 5))
				if r.Chance(1, 3) {
					n = 1010
				}
				h.submit(disklog.Stream(r.Below(2)), h.write(uint32(r.Below(9)), n, r.Uint64()))
				if r.Chance(1, 2) {
					h.run()
				}
			}
		}
		if r.Chance(1, 2) {
			rounds()
			h.run()
		}
		h.checkpointRuns(nil, 0)
		h.nameManifest()
		before := used()
		rounds()
		after := used()
		acked := h.log.DurableLSN()
		h.crashRandom(r)
		for s := range h.geo.SegmentCount {
			if !after[s] || before[s] || r.Chance(1, 4) {
				continue
			}
			if b := make([]byte, core.BlockSize); r.Chance(1, 2) {
				h.disk.Put(h.geo.LBA(s, 0), b)
			} else if hd, err := disklog.DecodeSegmentHeader(h.disk.Read(h.geo.LBA(s, 0), 1)); err == nil && hd.Index == s {
				h.disk.Put(h.geo.LBA(s, 0), h.earlierHeader(s))
			}
			if r.Chance(3, 4) {
				at := h.geo.LBA(s, uint32(r.Range(1, 5)))
				if times := int(r.Range(1, 5)); times < 4 {
					h.failTimes(at, times)
				} else {
					h.disk.StickyBad(at, at, sim.FailIO)
				}
			}
		}
		for start := 1; start <= 3; start++ {
			res := h.recover(disklog.ModeOpen)
			switch {
			case res.err != nil:
				refused++
			case silent(res, acked):
				t.Fatalf("seed %d, start %d: opened at LSN %d of %d acknowledged and said nothing", seed, start, res.durable, acked)
			case res.durable < acked:
				reported++
				return
			default:
				opened++
			}
			h.crashRandom(r)
		}
	})
	if seeds.Default() && (opened == 0 || refused == 0 || reported == 0) {
		t.Fatalf("seeds missed a case: %d opened whole, %d refused, %d said what they dropped", opened, refused, reported)
	}
	t.Logf("%d opened whole, %d refused, %d said what they dropped", opened, refused, reported)
}
