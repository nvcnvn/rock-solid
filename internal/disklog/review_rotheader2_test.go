package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// landAll has every write of the rounds in flight done and no flush, and gives the record writes' first blocks, in order.
func (h *harness) landAll() (recs []core.LBA) {
	for i := len(h.pending) - 1; i >= 0; i-- {
		if a := h.pending[i].act; a.Kind == core.ActDiskWrite {
			if !isSlotWrite(a) {
				recs = append(recs, a.LBA)
			}
			h.step(i)
		}
	}
	slices.Sort(recs)
	return recs
}

// many submits n one-block writes from chunk idx as one round, the lane being busy with round of chunk busy.
func (h *harness) many(busy, idx uint32, n int) {
	h.submit(disklog.Hot, h.chunkWrite(busy, 0, 1, 1))
	for i := range n {
		h.submit(disklog.Hot, h.chunkWrite(idx+uint32(i), 0, 1, 1))
	}
}

// A round that opens its segment is cut with neither the segment's header nor its own header's first sector landed; the start drops it.
// The next round that opens the segment lands its segment header alone: the dropped round does not come back.
func TestReviewAHeaderlessRoundLackingItsFirstSectorStaysDropped(t *testing.T) {
	data := chunkData(2, 1)
	for _, blocks := range []int{1, 2} {
		t.Run(fmt.Sprint(blocks), func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(128))
			item := func(idx uint32) disklog.Item {
				if blocks == 2 {
					return h.whole(idx, 1, data)
				}
				return h.write(idx, 120, 1)
			}
			h.submit(disklog.Cold, h.write(7, 1, 7))
			h.run()
			h.submit(disklog.Hot, item(3))
			recs := h.landAll()
			at := recs[0]
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at && (lba != at+1 || s != 0) })
			if res := h.reopen(); res.durable != 1 {
				t.Fatalf("durable %d, want 1", res.durable)
			}
			t.Logf("next sequence %d", h.log.NextOpenSeq())
			h.submit(disklog.Hot, item(4))
			recs = h.landAll()
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == recs[0] })
			res := h.recover(disklog.ModeOpen)
			back := slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return ev.Entries[0].Chunk == chunkOf(3) })
			if res.err != nil || res.durable != 1 || back {
				t.Errorf("same place %v: %v, durable %d, want 1; the dropped write is back: %v", recs[0] == at, res.err, res.durable, back)
			}
		})
	}
}

// Records of the log's data, no slots: the power cut leaves out the round before and the later round's first sector alone. A round that takes
// the first's place is acknowledged, and the next start ends the log at it.
func TestReviewADroppedLongHeaderStaysDropped(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.many(2, 1000, 120)
	recs := h.landAll()
	for len(recs) < 2 {
		t.Fatalf("records %v", recs)
	}
	first, second := recs[0], recs[1]
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba > second || lba == second && s != 0 })
	res := h.reopen()
	if res.durable != 1 {
		t.Fatalf("durable %d, want 1; records %d, %d", res.durable, first, second)
	}
	h.put(disklog.Hot, h.write(3, 1, 3))
	acked := h.log.DurableLSN()
	h.disk.Crash(func(int, core.LBA) bool { return false })
	res = h.recover(disklog.ModeOpen)
	if res.err != nil || res.durable != acked {
		t.Fatalf("one power cut and a clean restart: %v, durable %d of %d acknowledged; replayed %v", res.err, res.durable, acked, res.lsns())
	}
}

// A power cut leaves the newest round's parity sector alone out; the start keeps the round, and the log is idle. Then one sector rots.
func TestReviewARoundKeptWithoutItsParityIsSafeAgain(t *testing.T) {
	r := core.NewRand(9)
	for _, c := range []struct{ n, sector int }{{40, 0}, {40, 3}, {120, 9}} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.submit(disklog.Hot, h.chunkWrite(2, 0, 1, 1))
		for i := range c.n {
			h.submit(disklog.Hot, h.chunkWrite(uint32(100+i), 0, 1, 1))
		}
		for h.log.DurableLSN() < 2 {
			h.step(0)
		}
		at := h.landAll()[0]
		d, err := h.headerAt(at)
		if err != nil {
			t.Fatal(err)
		}
		last := at + core.LBA(d.Layout.HeaderBlocks) - 1
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != last || s != 7 })
		if res := h.reopen(); res.durable != 3 {
			t.Fatalf("durable %d, want 3", res.durable)
		}
		h.crashLanding()
		h.damageSector(r, at, c.sector, sectorDamage["a bit"])
		if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable != 3 && res.lost == 0 && len(res.doubted) == 0 {
			t.Errorf("%d entries, sector %d: the round a start served is dropped with no word: durable %d", c.n, c.sector, res.durable)
		} else {
			t.Logf("%d entries, sector %d: %v, durable %d, lost %d, %d in doubt", c.n, c.sector, res.err, res.durable, res.lost, len(res.doubted))
		}
	}
}

// As TestReviewAStaleCopy..., the round behind the header being the newest.
func TestReviewAStaleCopyOverTheNewestRound(t *testing.T) {
	r := core.NewRand(3)
	for _, name := range []string{"a bit", "zeros", "other bytes"} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(1)
		old, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: h.logID, Seq: 0, Index: 2, Stream: disklog.Cold})
		if err != nil {
			t.Fatal(err)
		}
		at := h.geo.LBA(2, 0)
		h.disk.Put(at, old)
		h.submit(disklog.Cold, h.write(7, 1, 7))
		h.stepWrites()
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at || s != 7 })
		if res := h.reopen(); res.durable != 2 {
			t.Fatalf("setup: durable %d", res.durable)
		}
		h.crashLanding()
		h.damageSector(r, at, 0, sectorDamage[name])
		res := h.recover(disklog.ModeOpen)
		t.Logf("%s: %v, durable %d of 2, lost %d, headerless %d, %d in doubt", name, res.err, res.durable, res.lost, res.headerless, len(res.doubted))
		if res.err == nil && res.durable != 2 {
			t.Errorf("%s: an acknowledged round is dropped", name)
		}
	}
}

// Two rounds in flight, the first with a rotted block, are dropped in doubt and marked; that start is cut with the marks landed but for the
// second's parity. The log goes on in the cold lane, and the second mark's first sector rots.
func TestReviewAFollowingMarkWithoutItsParityStaysAMark(t *testing.T) {
	for _, stream := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 4096, 8, cfg)
		h.put(disklog.Cold, h.write(1, 1, 1))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.submit(disklog.Hot, h.write(2, 1, 2))
		h.submit(disklog.Hot, h.write(3, 1, 3))
		recs := h.landAll()
		h.disk.Crash(func(int, core.LBA) bool { return true })
		h.disk.FlipBit(recs[0]+1, 100, 1)
		second, saved, cut := recs[1], h.read(recs[1], 1), false
		res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
			if cut || a.Kind != core.ActDiskFsync || slices.Equal(h.read(second, 1), saved) {
				return false
			}
			cut = true
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != second || s != 7 })
			return true
		})
		if !cut || res.durable != 2 {
			t.Fatalf("setup: cut %v, durable %d, %d in doubt", cut, res.durable, len(res.doubted))
		}
		h.put(stream, h.write(9, 1, 9))
		acked := h.log.DurableLSN()
		h.crashLanding()
		h.damageSector(core.NewRand(1), second, 0, sectorDamage["zeros"])
		res = h.recover(disklog.ModeOpen)
		back := slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return ev.Entries[0].Chunk == chunkOf(3) })
		if res.err != nil || res.durable != acked || back {
			t.Errorf("stream %d: %v, durable %d of %d acknowledged; the dropped write is back: %v", stream, res.err, res.durable, acked, back)
		}
	}
}

// At commit_depth 1, over chunk data an earlier pass left: a round of one small write is cut with its header lacking the first sector and an
// empty one, and the start drops it. The next round at its place is cut landing that empty sector alone, which completes the dropped header
// but for one sector: the dropped write does not come back.
func TestReviewALaterRoundsPaddingCompletesNoDroppedHeader(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	old := make([]byte, 40*core.BlockSize)
	core.NewRand(8).Fill(old)
	h.put(disklog.Hot, h.write(1, 1, 1))
	at := h.lastHeader() + 2
	h.disk.Put(at, old)
	h.crashLanding()
	if got := h.cutRound(h.write(2, 1, 2), func(b core.LBA, s int) bool { return b != 0 || s != 0 && s != 5 }); got != at {
		t.Fatalf("the round went to %d, not %d", got, at)
	}
	if res := h.reopen(); res.durable != 1 {
		t.Fatalf("durable %d, want 1", res.durable)
	}
	h.cutRound(h.write(3, 1, 3), func(b core.LBA, s int) bool { return b == 0 && s == 5 })
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.durable != 1 {
		t.Fatalf("%v, durable %d, want 1; replayed chunk %d, whose write an earlier start dropped", res.err, res.durable, res.replayed[len(res.replayed)-1].Entries[0].Chunk.Index)
	}
}
