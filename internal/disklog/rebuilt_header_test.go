package disklog_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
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

// longBehind leaves two rounds in flight in the hot lane at commit_depth 2, both written and none flushed: it, and behind it one of 120
// writes from chunk 1000 on, whose header takes two blocks and which starts at the block it returns. The round before them is durable.
func (h *harness) longBehind(it disklog.Item) core.LBA {
	h.t.Helper()
	before := h.log.DurableLSN()
	h.submit(disklog.Cold, h.write(9, 1, 9))
	h.submit(disklog.Hot, it)
	for i := range uint32(120) {
		h.submit(disklog.Hot, h.chunkWrite(1000+i, 0, 1, 1))
	}
	for h.log.DurableLSN() == before {
		h.step(0)
	}
	recs := h.landAll()
	at := recs[len(recs)-1]
	if d, err := h.headerAt(at); err != nil || d.Layout.HeaderBlocks != 2 || len(recs) != 2 {
		h.t.Fatalf("setup: %v, rounds at %v, the last with %d header blocks; want two, of 2", err, recs, d.Layout.HeaderBlocks)
	}
	return at
}

func replaysChunk(res *recovered, idx uint32) bool {
	return slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool {
		return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
	})
}

// A round that opens its segment is cut with neither the segment's header nor its own header's first sector landed; the start drops it.
// The next round that opens the segment lands its segment header alone: the dropped round, its header of one block or of two, stays dropped.
func TestARoundDroppedUnderNoHeaderStaysDroppedOnceItsSegmentHasOne(t *testing.T) {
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
			h.put(disklog.Cold, h.write(7, 1, 7))
			h.submit(disklog.Hot, item(3))
			at := h.landAll()[0]
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at && (lba != at+1 || s != 0) })
			if res := h.reopen(); res.durable != 1 {
				t.Fatalf("durable %d, want 1", res.durable)
			}
			h.submit(disklog.Hot, item(4))
			again := h.landAll()[0]
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == again })
			if res := h.recover(disklog.ModeOpen); again != at || res.err != nil || res.durable != 1 || replaysChunk(res, 3) {
				t.Errorf("rounds at blocks %d and %d: %v, durable %d, want 1; the dropped write is back: %v", at, again, res.err, res.durable, replaysChunk(res, 3))
			}
		})
	}
}

// Two rounds are in flight at commit_depth 2 when the power goes: nothing of the first lands, and of the second all but its header's
// first sector. Another round takes the first one's place and is acknowledged, one is in flight at the second one's when the power goes
// again, and nothing of it lands. The log ends at the last acknowledged round, and the second round stays dropped: its header lies in one
// block or in two, as the checksums of a slot write or as many entries.
func TestARoundDroppedBehindAGapStaysDroppedOnceTheGapIsFilled(t *testing.T) {
	data := chunkData(2, 1)
	for name, item := range map[string]func(h *harness, idx uint32) disklog.Item{
		"one block":  func(h *harness, idx uint32) disklog.Item { return h.write(idx, 120, 1) },
		"two blocks": func(h *harness, idx uint32) disklog.Item { return h.whole(idx, 1, data) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(128)
			cfg.CommitDepth = 2
			h := slotHarness(t, 4096, 8, cfg)
			h.put(disklog.Hot, item(h, 2))
			h.submit(disklog.Hot, item(h, 3))
			h.submit(disklog.Hot, item(h, 4))
			recs := h.landAll()
			first, second := recs[0], recs[1]
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
				return lba != second && (lba < first || lba >= second) || lba == second && s != 0
			})
			if res := h.reopen(); res.durable != 1 {
				t.Fatalf("opened at LSN %d, want 1", res.durable)
			}
			h.put(disklog.Hot, item(h, 3))
			acked := h.log.DurableLSN()
			if at := h.cutRound(item(h, 5), func(core.LBA, int) bool { return false }); at != second {
				t.Fatalf("the round went to %d, not %d", at, second)
			}
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || replaysChunk(res, 4) {
				t.Fatalf("recovered to LSN %d, %v, acknowledged %d; the dropped write is replayed: %v", res.durable, res.err, acked, replaysChunk(res, 4))
			}
		})
	}
	t.Run("many entries", func(t *testing.T) {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 4096, 8, cfg)
		h.put(disklog.Hot, h.write(1, 1, 1))
		second := h.longBehind(h.chunkWrite(2, 0, 1, 1))
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
			return lba > second && lba < h.geo.LBA(2, 0) || lba == second && s != 0
		})
		if res := h.reopen(); res.durable != 2 {
			t.Fatalf("opened at LSN %d, want 2", res.durable)
		}
		h.put(disklog.Hot, h.write(3, 1, 3))
		acked := h.log.DurableLSN()
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || replaysChunk(res, 1000) {
			t.Fatalf("one power cut and a clean restart: %v, durable %d of %d acknowledged; replayed %v", res.err, res.durable, acked, res.lsns())
		}
	})
}

// As above, but two rounds fill the gap in the same lane, so that the dropped round, which no start has seen, lies right behind the round
// that was given its LSN, and then behind one more recent: the log opens with every round, and the lane goes on over the dropped one.
func TestARoundDroppedUnseenBehindTheOneGivenItsLSNOpensTheLog(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 8, cfg)
	h.put(disklog.Hot, h.write(1, 1, 1))
	dropped := h.longBehind(h.write(2, 3, 2))
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba > dropped || lba == dropped && s != 0 })
	if res := h.reopen(); res.durable != 2 {
		t.Fatalf("opened at LSN %d, want 2", res.durable)
	}
	h.put(disklog.Hot, h.write(3, 1, 3))
	h.put(disklog.Hot, h.write(4, 1, 4))
	h.crashLanding()
	for start := range 2 {
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 4 || res.lost != 0 || replaysChunk(res, 1000) {
			t.Fatalf("start %d: %v, durable %d of 4, lost %d", start, res.err, res.durable, res.lost)
		}
		if h.disk.Flush(); !isZeroBlock(h.read(dropped, 1)) {
			t.Fatalf("start %d leaves the dropped header for the next one", start)
		}
	}
	h.put(disklog.Hot, h.write(5, 1, 5))
	if at := h.lastHeader(); at != dropped {
		t.Fatalf("the next round went to %d, not over the dropped one at %d", at, dropped)
	}
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 5 || res.lost != 0 {
		t.Fatalf("over the dropped round: %v, durable %d of 5, lost %d", res.err, res.durable, res.lost)
	}
}

// A power cut leaves out the parity sector alone of the newest round; the start keeps the round and serves it. Then any one sector of the
// header rots: the round is kept, or its writes are in doubt.
func TestARoundKeptWithoutItsParityIsSafeFromTheNextDamage(t *testing.T) {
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
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 3 && len(res.doubted) != c.n {
			t.Errorf("%d entries, sector %d: %v, durable %d, %d in doubt; the round a start served is dropped with no word", c.n, c.sector, res.err, res.durable, len(res.doubted))
		}
	}
}

// Two rounds in flight, the first with a rotted block, are dropped in doubt and marked; that start is cut with the marks landed but for the
// second one's parity. The log goes on in either lane, and the second mark's first sector rots: the mark stays one.
func TestAMarkBehindAnotherThatLandedWithoutItsParityStaysAMark(t *testing.T) {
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
		if res = h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || replaysChunk(res, 3) {
			t.Errorf("stream %d: %v, durable %d of %d acknowledged; the dropped write is back: %v", stream, res.err, res.durable, acked, replaysChunk(res, 3))
		}
	}
}

// A round of many writes is dropped in doubt, and the start that marks it is cut with the mark landed but for its parity. The next start is
// not cut. Then the mark's first sector rots: its writes stay in doubt, and the round stays dropped, though its data reads whole again.
func TestAMarkThatLandedWithoutItsParityStaysAMark(t *testing.T) {
	r := core.NewRand(2)
	for _, n := range []int{20, 120} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(4)
		last := h.manyInARound(n)
		bad := last.LBA + core.LBA(last.HeaderBlocks)
		h.disk.FlipBit(bad, 100, 1)
		h.crashLanding()
		saved, cut := h.read(last.LBA, 1), false
		res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
			if cut || a.Kind != core.ActDiskFsync || bytes.Equal(h.read(last.LBA, 1), saved) {
				return false
			}
			cut = true
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != bad-1 || s != 7 })
			return true
		})
		h.disk.Flush()
		if !cut || res.durable != last.LSN-1 || len(res.doubted) != n {
			t.Fatalf("setup: cut %v, durable %d, %d in doubt", cut, res.durable, len(res.doubted))
		}
		h.damageSector(r, last.LBA, 0, sectorDamage["zeros"])
		h.disk.FlipBit(bad, 100, 1)
		if res = h.recover(disklog.ModeOpen); res.err != nil || res.durable != last.LSN-1 || len(res.doubted) != n {
			t.Errorf("%d header blocks: %v, durable %d, %d in doubt; want %d and %d", last.HeaderBlocks, res.err, res.durable, len(res.doubted), last.LSN-1, n)
		}
	}
}

// staleCopy opens segment 2 with a round whose segment header lands but for its last sector, which holds an earlier header's, and starts.
func staleCopy(t *testing.T) (h *harness, at core.LBA) {
	t.Helper()
	h = slotHarness(t, 1024, 8, testConfig(0))
	h.twoBlockWrites(1)
	old, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: h.logID, Seq: 0, Index: 2, Stream: disklog.Cold})
	if err != nil {
		t.Fatal(err)
	}
	at = h.geo.LBA(2, 0)
	h.disk.Put(at, old)
	h.submit(disklog.Cold, h.write(7, 1, 7))
	h.stepWrites()
	h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba != at || s != 7 })
	if res := h.reopen(); res.durable != 2 {
		t.Fatalf("setup: durable %d", res.durable)
	}
	return h, at
}

// A segment's header landed but for its copy, over an earlier header's. Then its first sector rots: the stale copy hides neither the round
// behind the header, the newest, nor one acknowledged after it.
func TestAStaleCopyOfASegmentHeaderHidesNoRound(t *testing.T) {
	r := core.NewRand(3)
	for name, damage := range sectorDamage {
		for more := range 2 {
			h, at := staleCopy(t)
			if more > 0 {
				h.put(disklog.Cold, h.write(8, 1, 8))
			}
			acked := h.log.DurableLSN()
			h.crashLanding()
			h.damageSector(r, at, 0, damage)
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != acked || res.lost != 0 {
				t.Errorf("%s: %v, LSN %d of %d acknowledged, lost %v, LSN %d under no header", name, res.err, res.durable, acked, lostLSNs(res), res.headerless)
			}
		}
	}
}

// One bad read of the first sector of a segment's header whose copy is stale does not have a start write the stale one over the good one.
func TestOneMisreadOfASegmentHeaderIsNotWrittenBack(t *testing.T) {
	h, at := staleCopy(t)
	h.disk.Flush()
	sound := h.read(at, 1)
	old, err := disklog.AppendSegmentHeader(nil, disklog.SegmentHeader{LogID: h.logID, Seq: 0, Index: 2, Stream: disklog.Cold})
	if err != nil {
		t.Fatal(err)
	}
	torn := append(slices.Clone(sound[:7*sim.SectorSize]), old[7*sim.SectorSize:]...)
	misread := slices.Clone(torn)
	clear(misread[:sim.SectorSize])
	h.disk.Put(at, misread)
	reads := 0
	res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
		if reads == 1 {
			h.disk.Put(at, torn)
		}
		if a.Kind == core.ActDiskRead && a.LBA <= at && at < a.LBA+core.LBA(a.Len/core.BlockSize) {
			reads++
		}
		return false
	})
	if h.disk.Flush(); res.err != nil || res.durable != 2 || !bytes.Equal(h.read(at, 1), sound) {
		t.Fatalf("%v, durable %d of 2; the header on the disk is the one that landed last: %v", res.err, res.durable, bytes.Equal(h.read(at, 1), sound))
	}
}

// Either sector of a segment header's block rots, and the next start writes it back.
func TestADamagedSectorOfASegmentHeaderIsWrittenBack(t *testing.T) {
	for _, s := range []int{0, 7} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(1)
		h.put(disklog.Cold, h.write(7, 1, 7))
		h.crashLanding()
		at := h.geo.LBA(2, 0)
		sound := h.read(at, 1)
		h.damageSector(core.NewRand(1), at, s, sectorDamage["zeros"])
		if res := h.reopen(); res.durable != 2 {
			t.Fatal(res.durable)
		}
		if h.disk.Flush(); !bytes.Equal(h.read(at, 1), sound) {
			t.Errorf("sector %d of the header is not written back", s)
		}
	}
}

// A disk that takes no write refuses a start that has a damaged sector of an acknowledged record's header to write back, or whose flush
// after it fails, naming the header as that and not as one past the log's end. It opens with every record once it takes writes.
func TestAStartThatCannotWriteAHeaderBackSaysSo(t *testing.T) {
	for _, kind := range []core.ActionKind{core.ActDiskWrite, core.ActDiskFsync} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(4)
		last := h.manyInARound(20)
		h.crashLanding()
		h.damageSector(core.NewRand(1), last.LBA, 1, sectorDamage["zeros"])
		seen := 0
		h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
			if op.Kind == core.ActDiskFsync {
				seen++
			}
			return op.Kind == kind && (kind == core.ActDiskWrite || seen > 1)
		}})
		res := h.recover(disklog.ModeOpen)
		h.disk.ClearFaults()
		if ue := (*disklog.UnreadError)(nil); !errors.As(res.err, &ue) || ue.Rule != disklog.RuleHeal || ue.LBA != last.LBA {
			t.Errorf("a failed %v: %v; want the header at block %d not written back", kind, res.err, last.LBA)
		}
		if res = h.recover(disklog.ModeOpen); res.err != nil || res.durable != last.LSN {
			t.Errorf("once the disk takes writes: %v, durable %d of %d", res.err, res.durable, last.LSN)
		}
	}
}

// Blocks 0 and 1 of a slot segment fail their reads, so the caller may still fail the start, and one sector of a record's header is
// damaged: the start asks the caller before it writes the header back, and writes nothing where that one refuses.
func TestAStartTheIndexMayStillFailWritesNoHeaderBack(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Hot, h.whole(2, 2, chunkData(2, 2)))
	h.put(disklog.Hot, h.write(3, 1, 3))
	at := h.lastHeader()
	h.put(disklog.Hot, h.write(4, 1, 4))
	h.wantSlots(h.geo.SlotLBA(2, 0))
	h.disk.StickyBad(h.geo.LBA(2, 0), h.geo.LBA(2, 1), sim.FailIO)
	h.crashLanding()
	h.damageSector(core.NewRand(1), at, 0, sectorDamage["zeros"])
	h.refuseLost = true
	if res := h.recover(disklog.ModeOpen); res.err == nil || len(res.wrote) > 0 {
		t.Fatalf("%v; want the start refused and nothing written", res)
	}
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.durable != 4 || !slices.Equal(res.slotHeads, []uint32{2}) {
		t.Fatalf("%v, durable %d, slot heads %v; want 4 records and segment 2 left to the caller", res.err, res.durable, res.slotHeads)
	}
	if h.disk.Flush(); isZeroBlock(h.read(at, 1)[:sim.SectorSize]) {
		t.Fatal("the start the caller let go on did not write the header back")
	}
}

// A client's chunk with a block that would read as a header of the log with its first sector set right takes no slot: neither one whose
// last sector begins as a segment's header, nor one whose sectors but the first add up to the start of a record's.
func TestAChunkThatReadsAsAHeaderOnceSetRightTakesNoSlot(t *testing.T) {
	const block = 9 * core.BlockSize
	for name, craft := range map[string]func(b []byte){
		"a segment header's copy": func(b []byte) { copy(b[7*sim.SectorSize:], "RSOLIDSG") },
		"a record header's parity": func(b []byte) {
			for s := 1; s < 8; s++ {
				clear(b[s*sim.SectorSize:][:4])
			}
			copy(b[3*sim.SectorSize:], "RSRC")
		},
	} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		data := chunkData(2, 1)
		it := h.whole(2, 1, data)
		if !h.log.SlotAvailable(h.pool, it.Buf) {
			t.Fatal("no slot for plain data")
		}
		craft(h.pool.Bytes(it.Buf)[block:][:core.BlockSize])
		if h.log.SlotAvailable(h.pool, it.Buf) {
			t.Errorf("%s: a slot takes it", name)
		}
		h.pool.Free(it.Buf)
	}
}

// The newest record holds only Raft entries, and its header's first sector rots by a bit: the sector still names its place, so the record
// landed, and no start may drop it, as nothing would say so.
func TestARottedBitInTheFirstSectorOfARaftRoundCostsNothing(t *testing.T) {
	for off := range 60 {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 5000, 1))
		at := h.lastHeader()
		h.crashLanding()
		h.disk.FlipBit(at, off, 0x10)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 2 || res.lost != 0 {
			t.Errorf("a bit of byte %d rotted: %v, durable %d of 2, lost %d", off, res.err, res.durable, res.lost)
		}
	}
}

// One read of a sound header gives a wrong sector: the start reads it again, keeps the record and does not write it back.
func TestOneMisreadOfARecordHeaderWritesNoHeader(t *testing.T) {
	for s := range 8 {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(3)
		at := h.lastHeader()
		h.crashLanding()
		sound, reads := h.read(at, 1), 0
		h.damageSector(core.NewRand(1), at, s, sectorDamage["other bytes"])
		res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
			if reads > 0 {
				h.disk.Put(at, sound)
			}
			if a.Kind == core.ActDiskRead && a.LBA <= at && at < a.LBA+core.LBA(a.Len/core.BlockSize) {
				reads++
			}
			return false
		})
		if res.err != nil || res.durable != 3 || slices.ContainsFunc(res.wrote, func(w string) bool { return strings.HasPrefix(w, fmt.Sprintf("write %d+", at)) }) {
			t.Errorf("sector %d misread: %v, durable %d of 3, actions %v", s, res.err, res.durable, res.trace)
		}
	}
}

// The newest record holds the manifest, which a segment header names, as the round behind that header never landed. The record's first sector
// is gone: the segment header proves the record durable, and the log opens with it.
func TestAManifestRecordASegmentHeaderNamesNeedsNoFirstSector(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.checkpointRuns(nil, 0)
	pos := h.log.Manifest()
	h.submit(disklog.Cold, h.write(7, 1, 7))
	opened := h.landAll()[0]
	h.crashLanding(opened)
	h.damageSector(core.NewRand(1), h.geo.LBA(pos.Segment, pos.Block), 0, sectorDamage["zeros"])
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.manifest != pos || res.durable != pos.LSN || res.lost != 0 {
		t.Fatalf("%v, manifest %+v, durable %d, lost %d; want manifest %+v as the last record", res.err, res.manifest, res.durable, res.lost, pos)
	}
}
