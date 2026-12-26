package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// startsLosing opens the log n times, each after a power cut, and wants it to end at durable with lost alone lost.
func startsLosing(t *testing.T, h *harness, n int, durable uint64, lost ...uint64) {
	t.Helper()
	for start := 1; start <= n; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != durable || !slices.Equal(lostLSNs(res), lost) {
			t.Fatalf("start %d: %v; want %v lost of %d", start, res, lost, durable)
		}
		h.crashLanding()
	}
}

// Blocks 0 and 1 of a slot segment are bad, so recovery writes nothing before the store's index says what the segment is, and it asks the
// store only past a lost record. A free block that fails its reads then waits, as it needs no write yet, and so does a dead header there of a
// record that a checkpoint has passed since. With a record lost the store is asked, and the block is written over at once.
func TestABadFreeBlockBesideABadSlotHeadOpens(t *testing.T) {
	for _, c := range []string{"nothing lost", "a lost record", "a lost record and a torn round", "one lost before the checkpoint"} {
		t.Run(c, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.write(1, 1, 1))
			h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
			for i := uint32(3); i <= 5; i++ {
				h.put(disklog.Hot, h.write(i, 1, uint64(i)))
			}
			slot := h.geo.SlotLBA(2, 0) / core.LBA(h.geo.SegmentBlocks)
			at := placesOf(h)
			torn := h.writeUnflushed(disklog.Hot, h.write(6, 1, 6))[0]
			land := []core.LBA{torn}
			if c != "a lost record and a torn round" {
				land = nil
			}
			h.crashLanding(land...)
			free := at[5] + 2 + 5
			badHead := func() {
				h.disk.StickyBad(h.geo.LBA(uint32(slot), 0), h.geo.LBA(uint32(slot), 1), sim.FailIO)
			}
			switch c {
			case "nothing lost":
				h.failReads(free)
				badHead()
				startsLosing(t, h, 3, 5)
			case "a lost record", "a lost record and a torn round":
				h.failReads(free, at[4])
				badHead()
				startsLosing(t, h, 3, 5, 4)
			default:
				h.failReads(free, at[4])
				startsLosing(t, h, 1, 5, 4)
				h.reopen()
				checkpointAt(t, h, 5)
				durable := h.log.DurableLSN()
				h.crashLanding()
				badHead()
				startsLosing(t, h, 3, durable)
			}
		})
	}
}

// LSN 2 is a write and a Raft round and LSN 4 a round alone, and both rounds rot. The bad free block behind LSN 3 can have held LSN 4 and not
// LSN 2, and gets a dead header naming LSN 2: one naming LSN 4, whose loss says nothing of client writes, would have each
// later start lose a record that never was.
func TestABadFreeBlockIsGivenTheLSNOfALostWrite(t *testing.T) {
	h := slotHarness(t, 64, 12, testConfig(8))
	h.hostsRaft = true
	round := func(seed uint64) disklog.Item { return h.blob(disklog.BlobRaftEntries, 9, 100, seed) }
	h.submit(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
	h.submit(disklog.Hot, round(2))
	h.run()
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 3))
	h.put(disklog.Hot, round(4))
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 5))
	at := placesOf(h)
	h.crashLanding()
	h.disk.FlipBit(at[2]+2, 7, 1)
	h.disk.FlipBit(at[4]+1, 7, 1)
	h.failReads(at[3] + 2)
	startsLosing(t, h, 4, 5, 2, 4)
}

// A checkpoint has passed LSN 3, but for the replica whose round it holds, and at a later start that round fails its reads, as
// does a free block. The start halts the replica for good and writes over both. The round reads no better at the starts
// after it, or the dead header on the free block would name a record that is there, and stand for one that never was.
func TestAPinnedRoundThatFailedOnceStaysLost(t *testing.T) {
	p := roundLog{depth: 1, lanes: "chhhc", mixed: 3}
	h, _ := p.build(t)
	h.hostsRaft = true
	h.reopen()
	free := core.LBA(0)
	for _, ev := range h.eventsOf(disklog.Replayed) {
		if ev.LSN == 5 {
			free = ev.LBA + 2
		}
	}
	checkpointAt(t, h, h.log.DurableLSN(), disklog.CheckpointIndex{Owner: 9, ReplayLSN: 2})
	durable := h.log.DurableLSN()
	h.crashLanding()
	heal := h.failReads(p.blob, free)
	startsLosing(t, h, 1, durable, 3)
	heal()
	startsLosing(t, h, 3, durable, 3)
}

// A start that loses LSN 11 writes over no header of a record that is there: LSN 1's, behind the replay point, fails its reads for a
// while, and the blocks are live; LSN 3's rotted in its LSN alone and is the last of its lane.
func TestALossLeavesTheHeadersOfOtherRecordsAlone(t *testing.T) {
	h := slotHarness(t, 64, 12, testConfig(8))
	for i, l := range "hhc" {
		h.put(laneOf(l), h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	checkpointAt(t, h, 3)
	for i := h.log.DurableLSN(); i < 12; i++ {
		h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, 1, i+1))
	}
	at, durable := placesOf(h), h.log.DurableLSN()
	h.crashLanding()
	h.disk.FlipBit(at[3], 32, 1)
	first, last := bytes.Clone(h.disk.Durable(at[1])), bytes.Clone(h.disk.Durable(at[3]))
	h.failReads(at[1], at[11])
	startsLosing(t, h, 1, durable, 11)
	if !bytes.Equal(h.disk.Durable(at[1]), first) || !bytes.Equal(h.disk.Durable(at[3]), last) {
		t.Errorf("header of LSN 1 kept: %v, of LSN 3: %v; want both as they were", bytes.Equal(h.disk.Durable(at[1]), first), bytes.Equal(h.disk.Durable(at[3]), last))
	}
}

// A power cut lands the header of a Raft round in flight and not its data. The start that loses LSN 3 drops that round, and
// names for the operator the block of LSN 3 alone.
func TestATornRoundPastALostRecordIsNotNamedAsGivenUp(t *testing.T) {
	p := roundLog{depth: 1, lanes: "chhh", mixed: 3}
	h, _ := p.build(t)
	h.hostsRaft = true
	h.reopen()
	landed := h.writeUnflushed(disklog.Cold, h.blob(disklog.BlobRaftEntries, 9, 100, 5))
	h.crashLanding(landed[0])
	h.disk.FlipBit(p.blob, 7, 1)
	var rec *disklog.Recovery
	h.plant = func(r *disklog.Recovery) { rec = r }
	startsLosing(t, h, 1, 4, 3)
	if want := []disklog.LostAt{{LSN: 3, LBA: p.blob}}; !slices.Equal(rec.GivenUp(), want) {
		t.Errorf("given up %+v, want %+v", rec.GivenUp(), want)
	}
}

// LSN 2 is a Raft round alone, which rots. Behind LSN 3 in its segment lies a round the power cut caught, whose two-block header a start
// misreads and drops. The lane goes on in another segment, with a new LSN 4. Then the old header reads well, but the start wrote over it.
func TestAMisreadRoundInTheSegmentOfALostRoundDoesNotComeBack(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.hostsRaft = true
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 2))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
	at := placesOf(h)
	h.log.Hold()
	for i := range uint32(110) {
		h.submit(disklog.Hot, h.chunkWrite(3+i, 0, 1, uint64(i+4)))
	}
	h.log.Release(&h.ctx, &h.out)
	h.absorb()
	old := h.pending[0].act.LBA
	h.stepWrites()
	var all []core.LBA
	for b := range core.LBA(400) {
		all = append(all, old+b)
	}
	h.crashLanding(all...)
	h.disk.FlipBit(at[2]+1, 7, 1)
	h.disk.FlipBit(old, 2000, 1)
	startsLosing(t, h, 1, 3, 2)
	h.reopen()
	h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 90))
	h.crashLanding()
	h.disk.FlipBit(old, 2000, 1)
	startsLosing(t, h, 2, 4, 2)
}

// A start drops LSN 3 with its write in doubt and marks it, and the LSN goes to a new write in the other lane. That one's header fails its
// reads at a later start, and the power goes as the start writes over the places that may have held it. Then it reads well, so
// nothing is lost, and the old write is still in doubt: the mark that says so was not one of those places to write over.
func TestAMarkInDoubtOutlivesTheLossOfItsLSN(t *testing.T) {
	h := slotHarness(t, 64, 12, testConfig(8))
	for i, l := range "chc" {
		h.put(laneOf(l), h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	mark := placesOf(h)[3]
	h.crashLanding()
	h.disk.FlipBit(mark+1, 7, 1)
	doubts := func(res *recovered) bool {
		return slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(2) })
	}
	if res := h.reopen(); res.durable != 2 || !doubts(res) {
		t.Fatalf("start 1: %v; want the write of LSN 3 in doubt", res)
	}
	h.put(disklog.Hot, h.chunkWrite(50, 0, 1, 50))
	h.put(disklog.Hot, h.chunkWrite(51, 0, 1, 51))
	three := placesOf(h)[3]
	h.crashLanding()
	heal := h.failReads(three)
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.crashLanding(mark)
		return true
	}); !crashed {
		t.Fatal("start 2 wrote nothing")
	}
	heal()
	if res := h.reopen(); res.durable != 4 || len(res.lostRecords) > 0 || !doubts(res) {
		t.Errorf("start 3: %v; want none lost of 4, and the old write of LSN 3 in doubt", res)
	}
}
