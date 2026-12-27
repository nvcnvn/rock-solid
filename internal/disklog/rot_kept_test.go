package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// ownsRaft reports that a start replayed or called lost the Raft entries of shard owner.
func ownsRaft(res *recovered, owner uint32) bool {
	is := func(e disklog.Entry) bool { return e.Kind == disklog.EntryBlob && e.Owner == owner }
	return slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return slices.ContainsFunc(ev.Entries, is) }) ||
		slices.ContainsFunc(res.lostRecords, func(l disklog.LostRecord) bool { return l.Entries == nil || slices.ContainsFunc(l.Entries, is) })
}

// submitAt submits it and returns the first block of its round's record, and of its slot's data if it takes one.
func (h *harness) submitAt(it disklog.Item) (record, slot core.LBA) {
	h.t.Helper()
	n := len(h.pending)
	h.submit(disklog.Hot, it)
	for _, p := range h.pending[n:] {
		switch {
		case p.act.Kind != core.ActDiskWrite:
		case isSlotWrite(p.act):
			slot = p.act.LBA
		default:
			record = p.act.LBA
		}
	}
	if record == 0 {
		h.t.Fatal("the item's round did not go out at once")
	}
	return record, slot
}

// keptByATornRound is a log of commit_depth 2 where LSN 3 and 4 went out together and are acknowledged. The power went with
// LSN 5 and 6 in flight: nothing of LSN 5 landed, and the header of LSN 6, which names LSN 4 durable, its data too when whole.
// Then a block of LSN 3's data rots, in the log or in its slot. It returns the block of LSN 4's header.
func keptByATornRound(t *testing.T, three, four, six func(h *harness) disklog.Item, whole bool) (h *harness, at4 core.LBA) {
	t.Helper()
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h = slotHarness(t, 2048, 12, cfg)
	for i := range uint32(2) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	at3, slot := h.submitAt(three(h))
	at4, _ = h.submitAt(four(h))
	h.run()
	if got := h.log.DurableLSN(); got != 4 {
		t.Fatalf("durable up to %d, want 4", got)
	}
	h.submit(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	at6, _ := h.submitAt(six(h))
	h.stepWrites()
	h.disk.Crash(func(_ int, lba core.LBA) bool { return lba == at6 || whole && lba > at6 && lba < at6+4 })
	if slot == 0 {
		slot = at3 + 1
	}
	h.disk.FlipBit(slot, 7, 1)
	return h, at4
}

func writeItem(idx uint32) func(h *harness) disklog.Item {
	return func(h *harness) disklog.Item { return h.chunkWrite(idx, 0, 1, uint64(idx)) }
}

func slotItem(idx uint32) func(h *harness) disklog.Item {
	return func(h *harness) disklog.Item { return h.whole(idx, uint64(idx), chunkData(idx, uint64(idx))) }
}

func raftItem(owner uint32) func(h *harness) disklog.Item {
	return func(h *harness) disklog.Item { return h.blob(disklog.BlobRaftEntries, owner, 600, uint64(owner)) }
}

// Rounds of LSN 3, whose data has a rotted block, and of LSN 6, which alone proves LSN 3 durable.
var keptRounds = []struct {
	name       string
	three, six func(h *harness) disklog.Item
	whole      bool
}{
	{"a write kept by a write", writeItem(3), writeItem(6), true},
	{"a write kept by a write whose data never landed", writeItem(3), writeItem(6), false},
	{"a write kept by Raft entries", writeItem(3), raftItem(6), true},
	{"a write kept by Raft entries that never landed", writeItem(3), raftItem(6), false},
	{"a slot's data kept by a write", slotItem(3), writeItem(6), true},
	{"a slot's data kept by Raft entries that never landed", slotItem(3), raftItem(6), false},
}

// LSN 4 holds Raft entries. The first start keeps LSN 3, on the word of LSN 6's header, and replays LSN 4 to its shard. No later start
// before the log writes a round forgets LSN 4, and each says the same (#559).
func TestRaftEntriesOneStartReplayedAreReplayedByTheNext(t *testing.T) {
	for _, c := range keptRounds {
		t.Run(c.name, func(t *testing.T) {
			h, _ := keptByATornRound(t, c.three, raftItem(9), c.six, c.whole)
			for start := 1; start <= 4; start++ {
				res := h.recover(disklog.ModeOpen)
				if res.err != nil || !ownsRaft(res, 9) || res.durable != 4 || len(res.lostRecords) != 0 {
					t.Fatalf("start %d: %v, replayed %v up to %d, lost %v, doubted %v; want LSN 1 to 4, the Raft entries of LSN 4 among them",
						start, res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted)
				}
				h.crashLanding()
			}
		})
	}
}

// LSN 3 is a chunk of zeros in a slot, a block of which fails its reads from now on, and reads as zeros so. It is as bad as a rotted one: the
// header of LSN 6 has to go on proving LSN 3, or the next start ends the log before the Raft entries of LSN 4.
func TestASlotOfZerosWithABlockThatFailsKeepsItsProof(t *testing.T) {
	zeros := func(h *harness) disklog.Item { return h.whole(3, 3, make([]byte, core.ChunkSize)) }
	h, _ := keptByATornRound(t, zeros, raftItem(9), writeItem(6), true)
	slot := h.log.SlotsInUse(nil)[0]
	h.disk.FlipBit(slot, 7, 1) // keptByATornRound rotted it
	h.failReads(slot + 5)
	for start := 1; start <= 3; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || !ownsRaft(res, 9) || res.durable != 4 || len(res.lostRecords) != 0 {
			t.Fatalf("start %d: %v; want LSN 1 to 4, the Raft entries of LSN 4 among them", start, res)
		}
		h.crashLanding()
	}
}

// LSN 4 is a chunk write whose header rotted in its LSN. The first start calls it lost, so the disk's word proves no write absent, and
// every later one does too (#559).
func TestAWriteOneStartCalledLostIsCalledLostByTheNext(t *testing.T) {
	for _, c := range keptRounds {
		t.Run(c.name, func(t *testing.T) {
			h, at4 := keptByATornRound(t, c.three, writeItem(4), c.six, c.whole)
			disklogtest.RotHeader(h.disk, at4, lsnByte+1, 0xa8)
			for start := 1; start <= 4; start++ {
				res := h.recover(disklog.ModeOpen)
				if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{4}) || !slices.Contains(res.lsns(), 3) {
					t.Fatalf("start %d: %v, replayed %v up to %d, lost %v, doubted %v; want LSN 1 to 3, and 4 lost",
						start, res.err, res.lsns(), res.durable, lostLSNs(res), res.doubted)
				}
				h.crashLanding()
			}
		})
	}
}

// One start keeps LSN 3 on the word of LSN 6's header, which it marks. Then the log goes on for 40 lives of one acknowledged round each,
// two more in flight at the power cut and nothing of them, or all but the first, landing. Every start replays each acknowledged
// round and calls none lost, the one mark stays the only one, and a checkpoint is due only until a kept record names a newer LSN durable.
func TestTheMarkOfAKeptRecordStaysAloneAndNamesNoLoss(t *testing.T) {
	for _, landing := range []bool{false, true} {
		t.Run(fmt.Sprintf("landing %v", landing), func(t *testing.T) {
			h, _ := keptByATornRound(t, writeItem(3), raftItem(9), writeItem(6), true)
			acked := uint64(4)
			for life := range 40 {
				res := h.reopen()
				if res.durable != acked || len(res.lostRecords) != 0 || uint64(len(res.lsns())) != acked {
					t.Fatalf("life %d: replayed %v up to %d, lost %v; want every LSN up to %d", life, res.lsns(), res.durable, lostLSNs(res), acked)
				}
				if len(res.doubted) != 1 || res.doubted[0].Chunk != chunkOf(6) {
					t.Fatalf("life %d: %v in doubt; want the one write of the header marked", life, res.doubted)
				}
				if due := h.log.CheckpointDue(); due != (life == 0) {
					t.Fatalf("life %d: a checkpoint is due: %v", life, due)
				}
				h.put(disklog.Hot, h.chunkWrite(100, 0, 1, uint64(life+10)))
				acked++
				h.submit(disklog.Hot, h.chunkWrite(101, 0, 1, uint64(life+10)))
				last, _ := h.submitAt(h.chunkWrite(102, 0, 1, uint64(life+10)))
				h.stepWrites()
				h.disk.Crash(func(_ int, lba core.LBA) bool { return landing && lba >= last })
			}
		})
	}
}

// LSN 4 is a Raft round with a rotted block, so it is lost, and only the header of LSN 6 proves it: a Raft round in flight whose entries
// never landed. Every start opens and calls LSN 4 lost.
func TestALossOnlyARoundThatNeverLandedProvesOpensAtEveryStart(t *testing.T) {
	h, at4 := keptByATornRound(t, writeItem(3), raftItem(9), raftItem(6), false)
	h.disk.FlipBit(at4+1, 7, 1)
	for start := 1; start <= 4; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{4}) || !slices.Contains(res.lsns(), 3) {
			t.Fatalf("start %d: %v, replayed %v up to %d, lost %v; want LSN 1 to 3, and 4 lost", start, res.err, res.lsns(), res.durable, lostLSNs(res))
		}
		h.crashLanding()
	}
}

// commit_depth 2. A block of LSN 2's Raft entries rots, and one sector of LSN 3's header past its first. LSN 4, Raft entries of
// another shard that went out with LSN 3, is whole and acknowledged. No start opens and leaves out LSN 3 or 4 with no word of it.
func TestAWholeRaftRoundIsNotCutOffBehindALostOneAndARottedHeader(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 8, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 600, 2))
	two := h.lastHeader()
	three, _ := h.submitAt(h.chunkWrite(3, 0, 200, 3))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 4))
	h.run()
	if got := h.log.DurableLSN(); got != 4 {
		t.Fatalf("durable up to %d, want 4", got)
	}
	h.crashLanding()
	h.disk.FlipBit(two+1, 7, 1)
	h.disk.FlipBit(three, 600, 1)
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) || !slices.Equal(res.lsns(), []uint64{1, 3, 4}) {
			t.Fatalf("start %d: %v, replayed %v up to %d, lost %v; want LSN 1, 3 and 4, and 2 lost", start, res.err, res.lsns(), res.durable, lostLSNs(res))
		}
		h.crashLanding()
	}
}
