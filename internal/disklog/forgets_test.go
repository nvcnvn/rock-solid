package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// commit_depth 1. One record holds a write and a round of shard 9, which rots, and the newest record, a write, a round of shard 10 or a whole
// chunk in the slot lane, fails the reads of its header. That loss halts shard 9 and has every PG decide again, which covers a write and not a
// round of shard 10: the disk opens unless it hosts that shard and the block lies where a round may.
func TestABadBlockAtTheEndBesideALostRoundOpensUnlessAnotherShardsRoundMayLieThere(t *testing.T) {
	for _, newest := range []string{"write", "round", "slot"} {
		for _, shards := range [][]uint32{nil, {9}, {9, 10}} {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.hostsRaft, h.shards = true, shards
			h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
			h.put(disklog.Hot, h.whole(7, 7, chunkData(7, 7)))
			h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 1))
			h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 3))
			h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 4))
			h.run()
			h.put(disklog.Hot, h.chunkWrite(6, 0, 1, 6))
			switch newest {
			case "write":
				h.put(disklog.Hot, h.chunkWrite(8, 0, 1, 7))
			case "round":
				h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 10, 100, 5))
			default:
				h.put(disklog.Hot, h.whole(8, 8, chunkData(8, 8)))
			}
			acked, at := h.log.DurableLSN(), placesOf(h)
			lost, bad := acked-2, at[acked]
			h.crashLanding()
			h.disk.FlipBit(at[lost]+2, 7, 1)
			h.failReads(bad)
			was := slices.Clone(h.read(at[lost]+2, 1))
			opens := len(shards) < 2 || newest == "slot"
			for start := 1; start <= 2; start++ {
				res := h.recover(disklog.ModeOpen)
				var ue *disklog.UnreadError
				switch {
				case opens && (res.err != nil || res.durable != acked-1 || !slices.Equal(lostLSNs(res), []uint64{lost})):
					t.Fatalf("newest a %s, shards %v, start %d: %v; want %d lost of %d", newest, shards, start, res, lost, acked-1)
				case !opens && (!errors.As(res.err, &ue) || ue.LBA != bad || ue.Rule != disklog.RuleOutsideRecord):
					t.Fatalf("newest a %s, shards %v, start %d: %v; want it refused at block %d", newest, shards, start, res, bad)
				case !opens && !slices.Equal(was, h.read(at[lost]+2, 1)):
					t.Fatal("a refused start wrote over the lost round")
				}
				h.crashLanding()
			}
			if !opens {
				h.failReads()
				if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
					t.Errorf("the block reads well again: %v; want LSN %d", res, acked)
				}
			}
		}
	}
}

// As above, and the newest record, a round of shard 10, reads its header and not its data, or is the first of a segment whose first two blocks fail
// their reads, so that nothing says which lane it is of. The start names the record's header, or the segment's second block.
func TestABadBlockOfTheNewestRoundBesideALostOneIsNamed(t *testing.T) {
	for _, opens := range []bool{false, true} {
		for _, shards := range [][]uint32{{9}, {9, 10}} {
			h := slotHarness(t, 64, 12, testConfig(16))
			h.hostsRaft, h.shards = true, shards
			h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
			h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 2))
			h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 4))
			h.run()
			lost := h.log.DurableLSN()
			for i := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(10+i, 0, 12, 5))
			}
			if opens { // leaves 4 blocks of the segment
				h.put(disklog.Hot, h.chunkWrite(14, 0, 12, 5))
			}
			h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 10, 8*core.BlockSize, 6))
			acked, at := h.log.DurableLSN(), placesOf(h)
			seg := core.LBA(h.geo.SegmentBlocks)
			if first := at[acked]%seg == 1; first != opens {
				t.Fatalf("LSN %d at block %d", acked, at[acked]%seg)
			}
			h.crashLanding()
			h.disk.FlipBit(at[lost]+2, 7, 1)
			rule, names, bad := disklog.RulePastEnd, at[acked], []core.LBA{at[acked] + 1}
			if opens {
				rule, bad = disklog.RuleHeadBlocks, []core.LBA{at[acked] - 1, at[acked]}
			}
			h.failReads(bad...)
			res := h.recover(disklog.ModeOpen)
			var ue *disklog.UnreadError
			switch {
			case len(shards) == 1 && (res.err != nil || res.durable != acked-1 || !slices.Equal(lostLSNs(res), []uint64{lost})):
				t.Errorf("opens a segment %v, shards %v: %v; want %d lost of %d", opens, shards, res, lost, acked-1)
			case len(shards) == 2 && (!errors.As(res.err, &ue) || ue.LBA != names || ue.Rule != rule):
				t.Errorf("opens a segment %v, shards %v: %v; want it refused at block %d: %s", opens, shards, res, names, rule)
			}
		}
	}
}

// A round lost with its header known lies behind the index's replay LSN, and its halted replica pins it, so the disk's word on its
// chunks stands. The newest record, a client's write or, in the slot lane, a whole chunk, fails the reads of its header: nothing would tell its PG, so
// no start opens until it reads well. In the cold lane, where the cleaner's copies go, the same block costs nothing.
func TestABadBlockAtTheEndBesideAPinnedLostRoundIsNotSilent(t *testing.T) {
	for _, newest := range []string{"write", "slot", "cold"} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.hostsRaft = true
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 4))
		h.submit(disklog.Hot, h.chunkWrite(1, 0, 1, 3))
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
		h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 5))
		h.run()
		lost := h.log.DurableLSN()
		h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 6))
		round := placesOf(h)[lost] + 2
		h.crashLanding()
		disklogtest.RotHeader(h.disk, round, 7, 1)
		if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{lost}) {
			t.Fatalf("%v; want %d lost", res, lost)
		}
		checkpointAt(t, h, h.log.DurableLSN(), disklog.CheckpointIndex{Owner: 9, ReplayLSN: lost - 1})
		switch newest {
		case "write":
			h.put(disklog.Hot, h.chunkWrite(77, 0, 1, 77))
		case "slot":
			h.put(disklog.Hot, h.whole(77, 77, chunkData(77, 77)))
		default:
			h.put(disklog.Cold, h.chunkWrite(77, 0, 1, 77))
		}
		acked := h.log.DurableLSN()
		at := placesOf(h)[acked]
		h.crashLanding()
		h.failReads(at)
		for start := 1; start <= 2; start++ {
			res := h.recover(disklog.ModeOpen)
			var ue *disklog.UnreadError
			if newest == "cold" {
				if res.err != nil {
					t.Fatalf("a copy, start %d: %v; want it open", start, res)
				}
			} else if !errors.As(res.err, &ue) || ue.LBA != at {
				t.Fatalf("newest a %s, start %d: %v, the chunks from LSN %d; want it refused at block %d", newest, start, res, res.replayLSN, at)
			}
			h.crashLanding()
		}
		if h.failReads(); newest != "cold" {
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked {
				t.Errorf("newest a %s, it reads well again: %v; want LSN %d", newest, res, acked)
			}
		}
	}
}

// The header of LSN 3 in the shared hot lane fails its reads, and only LSN 4 in the slot lane tells that it was. The blocks that hide it are the
// lost record's: none may hold a newer one, also not the second of two in front of the lane's next record. Where the end of the cold lane may have
// held LSN 3 as well, the block at the hot lane's end may.
func TestALostRecordsOwnBlockHidesNoNewerOne(t *testing.T) {
	for _, c := range []struct {
		name           string
		behind, forget bool
		bad            func(at map[uint64]core.LBA) []core.LBA
	}{
		{"its header", false, false, func(at map[uint64]core.LBA) []core.LBA { return []core.LBA{at[3]} }},
		{"two blocks before the lane's last record", true, false, func(at map[uint64]core.LBA) []core.LBA { return []core.LBA{at[3], at[3] + 1} }},
		{"its header, and the cold lane's end", false, true, func(at map[uint64]core.LBA) []core.LBA { return []core.LBA{at[3], at[2] + 2} }},
	} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 2))
		h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 3))
		h.put(disklog.Hot, h.whole(7, 7, chunkData(7, 7)))
		if c.behind {
			h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
		}
		at := placesOf(h)
		h.crashLanding()
		h.failReads(c.bad(at)...)
		var rec *disklog.Recovery
		h.plant = func(r *disklog.Recovery) { rec = r }
		res := h.reopen()
		if err := rec.Forgets(false); !slices.Equal(lostLSNs(res), []uint64{3}) || (err != nil) != c.forget {
			t.Errorf("%s bad: %v, a newer one may lie in: %v", c.name, res, err)
		}
	}
}
