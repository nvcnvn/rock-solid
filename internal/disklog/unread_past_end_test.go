package disklog_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The headers of LSN 2 and of the newest records, 5 or 5 and 6, fail their reads at one start: it loses 2 and the log ends before 5. The
// disk serves a write in either lane, which has LSN 5, and then every block reads well. The disk opened, so it opens again, with the new
// write and with neither of the old ones: the disk told its PGs then that it may lack them.
func TestAHeaderPastTheEndThatReadsWellAgainStaysGone(t *testing.T) {
	for _, depth := range []int{1, 2} {
		for _, lanes := range []string{"hhhhh", "hhhccc"} {
			for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
				p := placesLog{depth: depth, lanes: lanes, bad: []uint64{2, 5, 6}[:len(lanes)-3]}
				h, _ := p.build(t)
				p.failing(h)
				if res := h.reopen(); res.durable != 4 || !slices.Equal(lostLSNs(res), []uint64{2}) {
					t.Fatalf("%v: start 1: %v; want 2 lost of 4", &p, res)
				}
				h.put(lane, h.chunkWrite(90, 0, 1, 90))
				h.failWhen = nil
				for start := 2; start <= 3; start++ {
					h.crashLanding()
					res := h.recover(disklog.ModeOpen)
					if res.err != nil || !slices.Equal(res.lsns(), []uint64{1, 3, 4, 5}) || !res.holds(90) || !slices.Equal(lostLSNs(res), []uint64{2}) {
						t.Errorf("%v, a write in lane %d: start %d: %v; want 1, 3, 4 and the new write", &p, lane, start, res)
					}
				}
			}
		}
	}
}

// The block past the end takes no write either: the start fails and names it, as it would read well later. Once it takes one, the disk opens.
func TestABlockPastTheEndThatTakesNoWriteFailsTheStart(t *testing.T) {
	p := placesLog{depth: 1, lanes: "hhhhh", bad: []uint64{2, 5}}
	h, _ := p.build(t)
	p.failing(h)
	reads := h.failWhen
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskWrite && a.LBA == p.at[5] {
			return core.DiskIO
		}
		return reads(a)
	}
	var unread *disklog.UnreadError
	if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &unread) || unread.LBA != p.at[5] || unread.Rule != disklog.RuleErase {
		t.Fatalf("start 1: %v; want it to fail at block %d", res.err, p.at[5])
	}
	h.crashLanding()
	h.failWhen = reads
	if res := h.reopen(); res.durable != 4 || !slices.Equal(lostLSNs(res), []uint64{2}) {
		t.Errorf("start 2: %v; want 2 lost of 4", res)
	}
}

// A power cut lands the first sector of a two-block header, and the next start loses a record in the other lane. It writes over the half as
// it does over a block it cannot read: left there, a later round of the same data could complete it.
func TestAHalfLandedHeaderIsWrittenOverPastALostRecord(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	data := chunkData(2, 1)
	h.put(disklog.Hot, h.whole(0, 1, data))
	for i := range uint32(2) {
		h.put(disklog.Cold, h.chunkWrite(1+i, 0, 1, uint64(i+2)))
	}
	lost := placesOf(h)[2]
	half := h.cutRound(h.whole(3, 1, data), func(block core.LBA, sector int) bool { return block == 0 && sector == 0 })
	was := bytes.Clone(h.read(half, 1))
	h.failReads(lost)
	if res := h.reopen(); res.durable != 3 || !slices.Equal(lostLSNs(res), []uint64{2}) {
		t.Fatalf("%v; want 2 lost of 3", res)
	}
	h.crashLanding()
	if isZeroBlock(was) || bytes.Equal(h.read(half, 1)[:512], was[:512]) {
		t.Errorf("the half header at block %d is still there", half)
	}
}

// The newest record is one of many small writes, whose header takes two blocks, in the lost record's own segment. The second block
// fails its reads, so the place names its LSN and yet holds no record. The new write goes to another segment, as this one holds the lost
// record's place.
func TestALongHeaderPastTheEndThatReadsWellAgainStaysGone(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	for i := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	for i := range uint32(110) {
		h.submit(disklog.Hot, h.chunkWrite(3+i, 0, 1, uint64(i+4)))
	}
	h.run()
	durable := h.eventsOf(disklog.Durable)
	if last := durable[len(durable)-1]; last.LSN != 5 || last.HeaderBlocks != 2 || last.Segment != durable[1].Segment {
		t.Fatalf("%+v; want LSN 5 with two header blocks in the segment of LSN 2", last)
	}
	at := placesOf(h)
	h.crashLanding()
	heal := h.failReads(at[2], at[5]+1)
	if res := h.reopen(); res.durable != 4 || !slices.Equal(lostLSNs(res), []uint64{2}) {
		t.Fatalf("start 1: %v; want 2 lost of 4", res)
	}
	h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 90))
	h.crashLanding()
	heal()
	if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(res.lsns(), []uint64{1, 3, 4, 5}) || !res.holds(200) {
		t.Errorf("start 2: %v; want 1, 3, 4 and the new write", res)
	}
}

// commit_depth 2. LSN 1 is acknowledged, and a power cut drops the round of LSN 2 and lands the one of LSN 3, right behind it in the same
// lane, which nobody acknowledged. The header of LSN 3 fails its reads at the next start, which opens past it with nothing lost, and the
// disk serves a write that takes the place of LSN 2, or two in the other lane. Then the header reads well: the disk opens, and the write
// of the old LSN 3 is not replayed behind the new one.
func TestADroppedRoundItsStartCouldNotReadDoesNotComeBack(t *testing.T) {
	for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		cfg := testConfig(8)
		cfg.CommitDepth = 2
		h := slotHarness(t, 64, 16, cfg)
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		end := placesOf(h)[1] + 2
		h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
		for i := 0; i < len(h.pending); {
			if h.pending[i].act.Kind == core.ActDiskWrite {
				h.step(i)
			} else {
				i++
			}
		}
		h.crashLanding(end+2, end+3)
		if r := h.read(end+2, 1); isZeroBlock(r) || !isZeroBlock(h.read(end, 1)) {
			t.Fatal("the cut did not land LSN 3 alone")
		}
		heal := h.failReads(end + 2)
		if res := h.reopen(); res.durable != 1 || len(res.lostRecords) != 0 {
			t.Fatalf("start 1: %v; want LSN 1 and none lost", res)
		}
		h.put(lane, h.chunkWrite(90, 0, 1, 90))
		if lane == disklog.Cold {
			h.put(lane, h.chunkWrite(91, 0, 1, 91))
		}
		acked := h.acked()
		h.crashLanding()
		heal()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.holds(2) {
			t.Errorf("lane %d, start 2: %v; want LSN %d and no write of the dropped round", lane, res, acked)
		}
	}
}

// commit_depth 2. LSN 2 is a whole chunk in a slot, and block 1 of its segment, chunk data, is bad or not. A power cut drops the round of
// LSN 5 and lands the one of LSN 6 behind it, which nobody acknowledged, and whose header fails its reads at the next start. The start opens,
// and the disk serves a write that takes LSN 5, or two in the other lane. Then the header reads well, and its write does not come back.
func TestADroppedRoundBesideABadSlotHeadDoesNotComeBack(t *testing.T) {
	for _, bad := range []bool{false, true} {
		for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 4096, 8, cfg)
			h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
			h.put(disklog.Hot, h.whole(7, 7, chunkData(7, 7)))
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
			h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 2))
			slot := h.geo.SlotLBA(uint32(uint64(h.eventsOf(disklog.Durable)[1].Entries[0].Segment)), 0) + 1
			end := placesOf(h)[4] + 2
			h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 2))
			h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 3))
			h.stepWrites()
			h.crashLanding(end+2, end+3)
			if isZeroBlock(h.read(end+2, 1)) || !isZeroBlock(h.read(end, 1)) {
				t.Fatal("the cut did not land LSN 6 alone")
			}
			fail := []core.LBA{end + 2}
			if bad {
				fail = append(fail, slot)
			}
			h.failReads(fail...)
			if res := h.reopen(); res.durable != 4 || len(res.lostRecords) != 0 || (len(res.slotHeads) != 0) != bad {
				t.Fatalf("bad %v start 1: %v, slot heads %v; want LSN 4 and none lost", bad, res, res.slotHeads)
			}
			h.put(lane, h.chunkWrite(90, 0, 1, 90))
			if lane == disklog.Cold {
				h.put(lane, h.chunkWrite(91, 0, 1, 91))
			}
			acked := h.acked()
			h.crashLanding()
			h.failReads(fail[1:]...)
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.holds(4) {
				t.Errorf("bad %v lane %d, start 2: %v; want LSN %d and no write of the dropped round", bad, lane, res, acked)
			}
		}
	}
}

// commit_depth 2. A power cut lands the round of LSN 4 whole and of the one behind it, LSN 5, the header alone, so a start keeps LSN 4 and
// a mark that puts the write of LSN 5 in doubt. At the next start the headers of LSN 2 and LSN 4 fail their reads: LSN 2 is lost and the
// log ends at LSN 3, in front of the mark. Then both read well: the disk opens with the write that has taken LSN 4 since.
// Start 1 is an older release's: the first record of one now proves LSN 4 durable, and start 2 reports it lost.
func TestAHeaderInFrontOfAMarkThatReadsWellAgainStaysGone(t *testing.T) {
	cfg := older(testConfig(8))
	cfg.CommitDepth = 2
	h := slotHarness(t, 64, 16, cfg)
	h.put(disklog.Cold, h.chunkWrite(0, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 2))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
	at := placesOf(h)
	four := at[3] + 2
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 4))
	h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 5))
	h.stepWrites()
	h.crashLanding(four, four+1, four+2)
	if res := h.reopen(); res.durable != 4 || len(res.lostRecords) != 0 || len(res.doubted) == 0 {
		t.Fatalf("start 1: %v; want LSN 4 and the write of LSN 5 in doubt", res)
	}
	h.crashLanding()
	heal := h.failReads(at[2], four)
	if res := h.reopen(); res.durable != 3 || !slices.Equal(lostLSNs(res), []uint64{2}) {
		t.Fatalf("start 2: %v; want 2 lost of 3", res)
	}
	h.put(disklog.Cold, h.chunkWrite(90, 0, 1, 90))
	h.crashLanding()
	heal()
	if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(res.lsns(), []uint64{1, 3, 4}) || !slices.Equal(lostLSNs(res), []uint64{2}) || !res.holds(90) {
		t.Errorf("start 3: %v; want 1, 3 and the new write, and 2 lost", res)
	}
}
