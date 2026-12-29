package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// At commit_depth 1, a client's write and a Raft round share the last record of a segment, and the round rots. The store opens, halts that
// one replica and serves on, and the replica pins the log before the record. A cleaner that frees and reuses every segment it may
// leaves the record its header, also where a bad free block of another lane may have held the record as well: only that
// header names the replica, and a store hosting Raft shards never opens again without it.
func TestTheCleanerLeavesTheSegmentOfALostRoundAHaltedReplicaPins(t *testing.T) {
	for _, freeBad := range []bool{false, true} {
		h := slotHarness(t, 64, 16, testConfig(16))
		h.poolBytes = 6 << 20
		h.hostsRaft = true
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
		for i := uint32(2); i <= 5; i++ { // 4 records of 13 blocks: the segment's blocks 1 to 52
			h.put(disklog.Hot, h.chunkWrite(i, 0, 12, uint64(i)))
		}
		h.submit(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
		h.submit(disklog.Hot, h.chunkWrite(7, 0, 1, 7))
		h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
		h.run()
		mixed := h.acked()
		h.put(disklog.Hot, h.chunkWrite(8, 0, 12, 8)) // opens the next segment
		at := placesOf(h)
		if seg := core.LBA(h.geo.SegmentBlocks); at[mixed+1]/seg == at[mixed]/seg {
			t.Fatalf("LSN %d is not the last of its segment", mixed)
		}
		h.crashLanding()
		h.disk.FlipBit(at[mixed]+2, 7, 1)
		if freeBad {
			h.failReads(at[1] + 2)
		}
		for start := 1; start <= 2; start++ {
			if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{mixed}) {
				t.Fatalf("free block bad %v, start %d: %v; want LSN %d lost", freeBad, start, res, mixed)
			}
			h.put(disklog.Hot, h.chunkWrite(20, 0, 1, 20))
			if start == 1 {
				h.crashLanding()
			}
		}
		checkpointAt(t, h, h.log.DurableLSN(), disklog.CheckpointIndex{Owner: 9, ReplayLSN: mixed - 1})
		for seg := range h.geo.SegmentCount {
			if u, _ := h.log.Usage(seg); h.log.Cleanable(seg) && !h.log.HoldsPiece(seg) && !h.log.HoldsManifestPiece(seg) {
				h.log.AddLive(seg, -int(u.Live)) // the cleaner moved what is live
				if err := h.log.Free(&h.ctx, seg, &h.out); err != nil {
					t.Fatal(err)
				}
				h.absorb()
			}
		}
		for i := uint32(0); h.log.FreeSegments() > 2; i++ {
			h.put(disklog.Hot, h.chunkWrite(30+i, 0, 12, uint64(30+i)))
		}
		h.crashLanding()
		h.failWhen = nil
		for start := 3; start <= 5; start++ {
			if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{mixed}) {
				t.Fatalf("free block bad %v, start %d, after the cleaner: %v; want LSN %d lost alone", freeBad, start, res, mixed)
			}
			h.crashLanding()
		}
	}
}

// Two flushes write over the places of a lost round whose header reads: its own block first, then the free ones. LSN 5 is a round the power cut
// caught in flight, whose header fails its reads at the first start, which drops it with no word and gives its LSN out again. Its block reads
// well at the next start, which finds one LSN 5 and not two: the first start wrote over it, though it had no header to erase.
func TestARoundNotReadBesideALostOneDoesNotComeBack(t *testing.T) {
	p := roundLog{depth: 1, lanes: "chhh", mixed: 3}
	h, _ := p.build(t)
	h.hostsRaft = true
	h.reopen()
	landed := h.writeUnflushed(disklog.Cold, h.chunkWrite(50, 0, 1, 50))
	h.crashLanding(landed[0], landed[0]+1)
	h.disk.FlipBit(p.blob, 7, 1)
	heal := h.failReads(landed[0])
	if res := h.reopen(); res.durable != 4 || !slices.Equal(lostLSNs(res), []uint64{3}) {
		t.Fatalf("the start that cannot read LSN 5: %v; want 3 lost of 4", res)
	}
	h.put(disklog.Hot, h.chunkWrite(60, 0, 1, 60))
	h.crashLanding()
	heal()
	for start := 1; start <= 3; start++ {
		if res := h.reopen(); res.durable != 5 || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d after it reads well: %v; want 3 lost of 5", start, res)
		}
		h.crashLanding()
	}
}

// Start 1 loses LSN 5 and LSN 8, and as a free block at the end of the cold lane's segment fails its reads, that block takes a dead header
// naming 8. Start 2 can read none of 7, 8, 9 and that block, and ends the log at 6. The cold lane then goes on in its next segment with a new
// LSN 7, and the power goes as LSN 8 is written, its data torn. The old dead header names 8 and lies before a record of LSN 7, so it
// says nothing of this LSN 8: that round was never acknowledged and is dropped, not lost.
// The disk is an older release's: start 1's first record would prove 7, 8 and 9 durable, and start 2 report them lost.
func TestADeadHeaderBeforeAnOlderRecordVouchesForNoNewRound(t *testing.T) {
	h := slotHarness(t, 64, 16, older(testConfig(16)))
	h.poolBytes = 6 << 20
	for i, l := range "ccchhchhh" {
		n := uint16(1)
		if l == 'c' {
			n = 12 // 4 of these leave 11 free blocks in the segment, and no room for a fifth
		}
		h.put(laneOf(l), h.chunkWrite(uint32(i), 0, n, uint64(i+1)))
	}
	at := placesOf(h)
	free := at[6] + 13 + 7
	h.crashLanding()
	h.failReads(at[5], at[8], free)
	if res := h.reopen(); res.durable != 9 || !slices.Equal(lostLSNs(res), []uint64{5, 8}) {
		t.Fatalf("start 1: %v; want 5 and 8 lost", res)
	}
	h.crashLanding()
	heal := h.failReads(at[7], at[8], at[9], free)
	if res := h.reopen(); res.durable != 6 || !slices.Equal(lostLSNs(res), []uint64{5}) {
		t.Fatalf("start 2: %v; want 5 lost of 6", res)
	}
	h.put(disklog.Cold, h.chunkWrite(70, 0, 12, 70))
	landed := h.writeUnflushed(disklog.Hot, h.chunkWrite(80, 0, 2, 80))
	h.crashLanding(landed[:1]...)
	heal()
	h.failReads(at[7], at[8], at[9])
	if res := h.reopen(); res.durable != 7 || !slices.Equal(lostLSNs(res), []uint64{5}) {
		t.Errorf("start 3: %v; want 5 lost alone of 7", res)
	}
}

// Each flush a start makes of what it wrote past the end of the log or over a lost record fails in turn. The error names a block of those
// writes, so that the operator looks at the right place of the disk.
func TestAFailedFlushOfRecoverysWritesNamesABlockItWasToFlush(t *testing.T) {
	flushes := 0
	for n := 1; ; n++ {
		h, _, end := lostRound(t)
		h.failReads(end)
		reads := h.failWhen
		var pending []core.LBA
		seen := 0
		h.failWhen = func(a core.Action) core.DiskError {
			switch {
			case a.Kind == core.ActDiskWrite:
				pending = append(pending, a.LBA)
			case a.Kind == core.ActDiskFsync && len(pending) > 0:
				if seen++; seen == n {
					return core.DiskIO
				}
				pending = nil
			}
			return reads(a)
		}
		res := h.recover(disklog.ModeOpen)
		if res.err == nil {
			break
		}
		flushes++
		var bad *disklog.UnreadError
		if !errors.As(res.err, &bad) || !slices.Contains(pending, bad.LBA) {
			t.Errorf("flush %d of blocks %v failed: %v; want one of them named", n, pending, res.err)
		}
	}
	if flushes != 3 {
		t.Errorf("%d flushes of recovery's writes, want 3: the lost round's block, then the free one, then the ends of the lanes", flushes)
	}
}

// A bad block keeps its segment from the cleaner only where it stands for a lost record: not a free block that need not
// have held the one lost, nor a header behind the replay point, which no start needs.
func TestABadBlockThatHidesNoLostRecordLeavesItsSegmentToTheCleaner(t *testing.T) {
	segOf := func(h *harness, at core.LBA) uint32 { return uint32(at / core.LBA(h.geo.SegmentBlocks)) }
	p := roundLog{depth: 1, lanes: "hchh", mixed: 3, rotted: true, idle: "c"}
	h, _ := p.build(t)
	p.failing(h)
	h.reopen()
	if cold, hot := segOf(h, p.bad[0]), segOf(h, p.blob); h.log.Held(cold) || !h.log.Held(hot) {
		t.Errorf("the segment of a bad free block is held: %v; that of the lost round: %v, want that one alone", h.log.Held(cold), h.log.Held(hot))
	}

	h = slotHarness(t, 64, 16, testConfig(8))
	for i := range uint32(4) {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
	}
	at := placesOf(h)
	checkpointAt(t, h, 4)
	h.put(disklog.Hot, h.chunkWrite(9, 0, 1, 9))
	h.crashLanding()
	h.disk.FlipBit(at[2], 60, 1)
	if res := h.reopen(); len(res.lostRecords) > 0 || h.log.Held(segOf(h, at[2])) {
		t.Errorf("a bad header behind the replay point: %v, its segment held: %v; want neither lost nor held", res, h.log.Held(segOf(h, at[2])))
	}
}

// checkpointAt checkpoints the chunks at LSN lsn and names the manifest in a segment header.
func checkpointAt(t *testing.T, h *harness, lsn uint64, more ...disklog.CheckpointIndex) {
	t.Helper()
	if err := h.log.BeginCheckpoint(append([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: lsn}}, more...)); err != nil {
		t.Fatal(err)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.nameManifest()
}
