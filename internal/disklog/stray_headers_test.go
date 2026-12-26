package disklog_test

import (
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// placesOf is where each acknowledged record lies.
func placesOf(h *harness) map[uint64]core.LBA {
	at := map[uint64]core.LBA{}
	for _, ev := range h.eventsOf(disklog.Durable) {
		at[ev.LSN] = ev.LBA
	}
	return at
}

// twoLanes is a log of acknowledged writes of one block, commit_depth 1: LSN 1 in the cold lane, 2 to 4 in the hot one. end is the
// block past the cold lane's record.
func twoLanes(t *testing.T) (h *harness, at map[uint64]core.LBA, end core.LBA) {
	h = slotHarness(t, 64, 16, testConfig(8))
	h.put(disklog.Cold, h.chunkWrite(0, 0, 1, 1))
	for i := range uint32(3) {
		h.put(disklog.Hot, h.chunkWrite(1+i, 0, 1, uint64(i+2)))
	}
	at = placesOf(h)
	h.crashLanding()
	return h, at, at[1] + 2
}

// The header of LSN 2 is unreadable, and so are the blocks where the other lane goes on, which never held a record. The first start
// loses LSN 2 and writes its dead header over them all, and no power goes. Then every block reads well. However many writes go in front
// of those dead headers, each later start loses LSN 2 and nothing else.
func TestAWriteInFrontOfADeadHeaderMakesNoFurtherLoss(t *testing.T) {
	for _, blocks := range []core.LBA{1, 3, 16} {
		h, at, end := twoLanes(t)
		bad := []core.LBA{at[2]}
		for i := range blocks {
			bad = append(bad, end+i)
		}
		heal := h.failReads(bad...)
		if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{2}) {
			t.Fatalf("%d blocks, start 1: %v; want 2 lost", blocks, res)
		}
		heal()
		for start := uint32(2); start <= 6; start++ {
			h.put(disklog.Cold, h.chunkWrite(90+start, 0, 1, 90))
			h.crashLanding()
			if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{2}) {
				t.Fatalf("%d blocks, start %d: %v; want 2 lost alone", blocks, start, res)
			}
		}
	}
}

// Up to four headers of five or six acknowledged writes are unreadable at one start, which ends, and the disk serves a write in each lane. The
// starts after it read every block well, replay what the first one did and the two writes, and lose what it lost.
func TestAStartAfterOneThatEndedLosesTheSame(t *testing.T) {
	for _, depth := range []int{4, 2, 1} {
		for _, lanes := range []string{"hhchch", "hhchc"} {
			for set := 1; set < 1<<len(lanes); set++ {
				p := placesLog{depth: depth, lanes: lanes, full: true}
				for i := range uint64(len(lanes)) {
					if set>>i&1 != 0 {
						p.bad = append(p.bad, i+1)
					}
				}
				if len(p.bad) > 4 {
					continue
				}
				h, _ := p.build(t)
				p.failing(h)
				first := h.recover(disklog.ModeOpen)
				if first.err != nil {
					continue
				}
				h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
				h.put(disklog.Cold, h.chunkWrite(201, 0, 1, 201))
				h.failWhen = nil
				for start := 2; start <= 3; start++ {
					h.crashLanding()
					res := h.recover(disklog.ModeOpen)
					want := append(slices.Clone(first.lsns()), first.durable+1, first.durable+2)
					if res.err != nil || !slices.Equal(res.lsns(), want) || !slices.Equal(lostLSNs(res), lostLSNs(first)) {
						t.Errorf("%v: start 1: %v; start %d: %v", &p, first, start, res)
						break
					}
				}
			}
		}
	}
}

// A start loses LSN 4 and the power goes with its dead header only over the block past the other lane's record. That block is
// unreadable at the next start too, which finds LSN 4 whole and loses LSN 1, and the disk serves. Once a checkpoint past both is what a
// restart replays from, the dead header that was left is settled: a start that reads it says nothing of it.
func TestASettledDeadHeaderIsQuiet(t *testing.T) {
	h := slotHarness(t, 64, 16, testConfig(8))
	for i, s := range []disklog.Stream{disklog.Hot, disklog.Cold, disklog.Hot, disklog.Hot, disklog.Hot} {
		h.put(s, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	at := placesOf(h)
	h.crashLanding()
	end := at[2] + 2
	h.failReads(at[4], end)
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.crashLanding(end)
		return true
	}); !crashed {
		t.Fatal("the first start wrote nothing")
	}
	heal := h.failReads(at[1], end)
	if res := h.reopen(); !slices.Equal(lostLSNs(res), []uint64{1}) {
		t.Fatalf("start 2: %v; want 1 lost", res)
	}
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	h.crashLanding()
	heal()
	if res := h.reopen(); len(res.lostRecords) != 0 {
		t.Errorf("after the checkpoint: %v; want none lost", res)
	}
}

// LSNs 1 to 3 lie in the hot lane, 4 and 5 in the cold one. The headers of 2, 4 and 5 and the data of 4 are unreadable: a start loses
// 2, and the power goes with its dead header only over the two blocks of 4. All reads well but a block past the log's end. The next start
// replays 2, loses 4, which one of the two dead headers hid, and takes the other for no sign of a record past 5. It names the block of 4
// alone as given up, as 2 is there.
func TestAStrayDeadHeaderHidesOnlyARecordOfItsPlace(t *testing.T) {
	h := slotHarness(t, 64, 16, testConfig(8))
	for i, s := range []disklog.Stream{disklog.Hot, disklog.Hot, disklog.Hot, disklog.Cold, disklog.Cold} {
		h.put(s, h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
	}
	at := placesOf(h)
	h.crashLanding()
	heal := h.failReads(at[2], at[4], at[4]+1, at[5])
	if _, crashed := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.crashLanding(at[4], at[4]+1)
		return true
	}); !crashed {
		t.Fatal("the first start wrote nothing")
	}
	heal()
	h.failReads(at[5] + 2)
	var rec *disklog.Recovery
	h.plant = func(r *disklog.Recovery) { rec = r }
	res := h.reopen()
	if !slices.Equal(res.lsns(), []uint64{1, 2, 3, 5}) || !slices.Equal(lostLSNs(res), []uint64{4}) {
		t.Errorf("%v; want 4 lost and the rest replayed", res)
	}
	if i := slices.IndexFunc(rec.GivenUp(), func(l disklog.LostAt) bool { return l.LSN != 4 }); i >= 0 {
		t.Errorf("given up %+v; want LSN 4 alone", rec.GivenUp())
	}
}

// 4,096 blocks in a row fail their reads in a log of 16,000 records, near the most a start replays. A start over the marks they left
// takes a few times as long as one of the whole log, not minutes: the owner's loop waits for it.
func TestAStartOverALargeBadRangeIsNotSlow(t *testing.T) {
	const records, blocks = 16000, 4096
	cfg := testConfig(0)
	cfg.MaxReplayBytes = 256 << 20
	h := slotHarness(t, 16384, 16, cfg)
	h.poolBytes = 24 << 20
	var from core.LBA
	for i := range records {
		h.events = nil
		h.put([]disklog.Stream{disklog.Hot, disklog.Cold}[i%2], h.chunkWrite(uint32(i), 0, 1, uint64(i+1)))
		if i == 1000 {
			from = h.eventsOf(disklog.Durable)[0].LBA
		}
	}
	h.crashLanding()
	start := func() (time.Duration, int) {
		begin := time.Now()
		res := h.reopen()
		took := time.Since(begin)
		h.crashLanding()
		return took, len(res.lostRecords)
	}
	whole, _ := start()
	written := map[core.LBA]bool{}
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskWrite {
			written[a.LBA] = true
		}
		for l := max(a.LBA, from); a.Kind == core.ActDiskRead && l < min(from+blocks, a.LBA+core.LBA(a.Len/core.BlockSize)); l++ {
			if !written[l] {
				return core.DiskIO
			}
		}
		return core.DiskOK
	}
	for n := 1; n <= 2; n++ {
		if took, lost := start(); lost != blocks/2 || took > 30*whole {
			t.Errorf("start %d lost %d records in %v; want %d, and at most 30 times the %v of the whole log", n, lost, took, blocks/2, whole)
		}
	}
}
