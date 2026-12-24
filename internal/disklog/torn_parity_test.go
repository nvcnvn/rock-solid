package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A power cut lands of a round's header only its last sector, over what the segment held before, and the round is dropped: no start can
// tell that sector from any other bytes. A later round of the same size is written at the same place, and a second cut lands all of its
// header but the first and the last sector, which are zeros in both, and with them make up the dropped round's header but for its first
// sector. The log opens with every acknowledged round, and the dropped one stays dropped: no start replays it, though one may report its
// write in doubt.
func TestADroppedRoundsLastSectorIsNotCompletedByALaterRound(t *testing.T) {
	for _, c := range []struct {
		name string
		// opens is set where the rounds open their segment, between whether another round is acknowledged between the two.
		opens, between bool
	}{
		{"in an open segment, the LSN given to another round", false, true},
		{"in an open segment, the LSN given to the second round", false, false},
		{"opening its segment, the LSN given to another round", true, true},
		{"opening its segment, the LSN given to the second round", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			lane, header, at := disklog.Hot, core.LBA(0), h.geo.LBA(1, 3)
			h.put(disklog.Hot, h.write(1, 1, 1))
			if c.opens {
				lane, header, at = disklog.Cold, 1, h.geo.LBA(2, 0)
			}
			old := make([]byte, 16*core.BlockSize)
			core.NewRand(1).Fill(old)
			h.disk.Put(at, old)
			cut := func(version uint64, lands func(block core.LBA, sector int) bool) {
				h.submit(lane, h.write(5, 2, version))
				h.stepWrites()
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lands(lba-at, s) })
			}
			cut(77, func(b core.LBA, s int) bool { return b > header || b == header && s == 7 })
			if res := h.reopen(); res.durable != 1 || len(res.doubted) != 0 {
				t.Fatalf("opened at LSN %d, %d writes in doubt; want 1 and none", res.durable, len(res.doubted))
			}
			acked := uint64(1)
			if c.between {
				other := disklog.Cold
				if c.opens {
					other = disklog.Hot
				}
				h.put(other, h.write(7, 1, 7))
				acked++
			}
			cut(78, func(b core.LBA, s int) bool { return b < header || b == header && s > 0 && s < 7 })
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || res.durable != acked || res.lost != 0 || slices.ContainsFunc(res.doubted, func(e disklog.Entry) bool { return e.Version != 77 }) || res.headerless != 0 {
				t.Fatalf("recovered to LSN %d, %v, lost LSN %d, %d writes in doubt, LSN %d under no header; want LSN %d, and only the dropped write in doubt", res.durable, res.err, res.lost, len(res.doubted), res.headerless, acked)
			}
			if h.disk.Flush(); c.between && !isZeroBlock(h.read(at+header, 1)) {
				t.Fatal("the dropped header, whose LSN another round has, is left for the next start")
			}
			for _, ev := range res.replayed {
				for _, e := range ev.Entries {
					if e.Version == 77 {
						t.Fatalf("LSN %d brings back a write that an earlier start dropped", ev.LSN)
					}
				}
			}
		})
	}
}

// A round in flight lands whole but for one sector of its header, and the start after the power cut keeps it, unless that is the first
// sector: then it reports the round's write in doubt. That start may be cut short itself, at any write of its own, landing any one sector
// of it or none: a later start still finds the same, and a header it keeps is then on the disk as the log wrote it, with every other record.
func TestARoundThatLandedButForASectorIsWrittenBackAsSent(t *testing.T) {
	for _, n := range []uint16{1, 120} {
		for missing := range 8 {
			for torn := range 9 {
				h := smallHarness(t, 256, testConfig(128))
				h.twoBlockWrites(3)
				before := h.read(h.geo.LBA(1, 0), 10)
				at := h.lastHeader() + 3
				old := make([]byte, 16*core.BlockSize)
				core.NewRand(1).Fill(old)
				h.disk.Put(at, old)
				h.submit(disklog.Hot, h.write(5, n, 5))
				h.stepWrites()
				sent := h.read(at, 1)
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at || s != missing })
				cut := false
				res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
					if cut || a.Kind != core.ActDiskFsync || h.writes == 0 {
						return false
					}
					h.disk.CrashSectors(func(_ int, _ core.LBA, s int) bool { return s == torn })
					cut = true
					return true
				})
				kept, doubted := uint64(4), 0
				if missing == 0 {
					kept, doubted = 3, 1
				}
				if res.err != nil || res.durable != kept || res.lost != 0 || len(res.doubted) != doubted {
					t.Fatalf("%d blocks, sector %d missing, a start cut short %v: LSN %d, %v, lost %d, %d in doubt; want LSN 4 kept, or in doubt without its first sector", n, missing, cut, res.durable, res.err, res.lost, len(res.doubted))
				}
				h.disk.Flush()
				if missing > 0 && !bytes.Equal(h.read(at, 1), sent) || !bytes.Equal(h.read(h.geo.LBA(1, 0), 10), before) {
					t.Fatalf("%d blocks, sector %d missing, a start cut short %v: the header, or a record before it, is not as the log wrote it", n, missing, cut)
				}
			}
		}
	}
}

// A power cut lands of a segment's new header only the block's last sector, its copy, behind the header of an earlier use, which is what
// reads. The sequence the copy names is not given out again: were it, two segments would hold it once the first sector is overwritten.
func TestTheSequenceOfAHiddenSegmentHeaderIsNotGivenOutAgain(t *testing.T) {
	h := smallHarness(t, 32, testConfig(16))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Cold, h.write(2, 1, 2))
	h.crashLanding()
	hidden := h.segmentHeader(2)
	hidden.Seq += 5
	b, err := disklog.AppendSegmentHeader(nil, hidden)
	if err != nil {
		t.Fatal(err)
	}
	block := h.read(h.geo.LBA(2, 0), 1)
	copy(block[core.BlockSize-512:], b[core.BlockSize-512:])
	h.disk.Put(h.geo.LBA(2, 0), block)
	if res := h.reopen(); res.durable != 2 {
		t.Fatalf("opened at LSN %d, want 2", res.durable)
	}
	if next := h.log.NextOpenSeq(); next <= hidden.Seq {
		t.Fatalf("the next segment opens at sequence %d, want one past %d", next, hidden.Seq)
	}
}
