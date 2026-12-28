package disklog_test

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A log of LSNs 1 to 5, whose newest record a start does not see: its header fails its reads beside a lost record's, or the drive returns
// zeros or garbage for it and calls the read good. That start opens without LSN 5, and its number is given out again. However many writes
// follow and wherever, every later start, when the header reads well again, opens the disk and holds what was written since, and not the old record.
func TestWhatAStartOpenedWithoutNeverComesBack(t *testing.T) {
	for kind, fault := range unseenNewest {
		for _, lanes := range []string{"hhhhh", "hhchc"} {
			for _, writes := range []int{0, 1, 3} {
				for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
					t.Run(fmt.Sprintf("%s/%s/%d in %d", kind, lanes, writes, lane), func(t *testing.T) {
						p := placesLog{depth: 1, lanes: lanes}
						h, _ := p.build(t)
						heal := fault(h, p.at)
						first := h.reopen()
						if first.durable != 4 {
							t.Fatalf("start 1: %v; want the log to end at 4", first)
						}
						for i := range writes {
							h.put(lane, h.chunkWrite(uint32(90+i), 0, 1, uint64(90+i)))
						}
						heal()
						h.openWithout(4, 90, writes)
					})
				}
			}
		}
	}
}

// unseenNewest is the ways a start does not see LSN 5 of a log of five, until heal.
var unseenNewest = map[string]func(h *harness, at map[uint64]core.LBA) (heal func()){
	"unread": func(h *harness, at map[uint64]core.LBA) func() { return h.failReads(at[2], at[5]) },
	"zeros": func(h *harness, at map[uint64]core.LBA) func() {
		return h.readWrong(make([]byte, core.BlockSize), at[5])
	},
	"garbage": func(h *harness, at map[uint64]core.LBA) func() {
		return h.readWrong(bytes.Repeat([]byte{0xa5}, core.BlockSize), at[5])
	},
	"zeros beside a lost record": func(h *harness, at map[uint64]core.LBA) func() {
		fail, wrong := h.failReads(at[2]), h.readWrong(make([]byte, core.BlockSize), at[5])
		return func() { fail(); wrong() }
	},
}

// As above, and the power goes in each of the first two starts, at any of their writes or flushes, any one of the blocks not yet flushed landing. Whatever
// they left, the third start opens, and what it says of LSN 5 each later one says.
func TestWhatAStartOpenedWithoutNeverComesBackAfterCutStarts(t *testing.T) {
	for kind, fault := range unseenNewest {
		for _, lanes := range []string{"hhhhh", "hhchc"} {
			t.Run(kind+"/"+lanes, func(t *testing.T) {
				p := placesLog{depth: 1, lanes: lanes}
				h, _ := p.build(t)
				hurt := func() { fault(h, p.at) }
				cuts, gone := 0, 0
				for _, one := range h.cutOnce(h.image(nil), hurt) {
					for _, two := range h.cutOnce(one.im, hurt) {
						for _, healed := range []bool{false, true} {
							cuts++
							h.load(two.im)
							heal := fault(h, p.at)
							if healed {
								heal()
							}
							third := h.reopen()
							h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
							heal()
							if !third.holds(4) {
								gone++
								h.openWithout(4, 90, 1)
							} else if res := h.recover(disklog.ModeOpen); res.err != nil || !res.holds(4) || !res.holds(90) {
								t.Errorf("start 4: %v; want LSN 5, which start 3 replayed, and the write since", res)
							}
							if t.Failed() {
								t.Fatalf("start 1 cut at %s, start 2 at %s, start 3 healed %v: %v", one.how, two.how, healed, third)
							}
						}
					}
				}
				if cuts < 6 || gone == 0 {
					t.Fatalf("%d ways to cut two starts, %d without LSN 5", cuts, gone)
				}
			})
		}
	}
}

// openWithout starts the disk three times more: each opens with the writes of chunks from first on and not with chunk gone's.
func (h *harness) openWithout(gone, first uint32, writes int) {
	h.t.Helper()
	for start := 2; start <= 4; start++ {
		h.crashLanding()
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			h.t.Fatalf("start %d: the disk that served is refused: %v", start, res.err)
		}
		if res.holds(gone) {
			h.t.Errorf("start %d: %v; the record start 1 opened without is back", start, res)
		}
		for i := range writes {
			if !res.holds(first + uint32(i)) {
				h.t.Errorf("start %d: %v; the write of chunk %d is gone", start, res, first+uint32(i))
			}
		}
	}
}

// readWrong has every read of the blocks at give b and no error, until heal or a write of the block.
func (h *harness) readWrong(b []byte, at ...core.LBA) (heal func()) {
	h.wrong = map[core.LBA][]byte{}
	for _, l := range at {
		h.wrong[l] = b
	}
	return func() { maps.DeleteFunc(h.wrong, func(core.LBA, []byte) bool { return true }) }
}

// The cold lane's segment ends in chunk 3's record, the newest the checkpoint lists there and past the index's replay LSN, whose header fails its reads. Two
// rounds of commit_depth 2 were in flight at a power cut: the first landed in part, the second, version 5 of a block, whole, and its header fails its reads for
// one start. That start opens without version 5, and a client's write of the same block, version 20, is acknowledged in the hot lane. The next start may not
// deliver version 5 after version 20: the owner's index keeps what it is given last.
func TestAnAcknowledgedWriteIsNotHiddenByOneDroppedBefore(t *testing.T) {
	oldOverNew(t, disklog.Cold, func(h *harness) { h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 20)) })
}

// The lanes the chunk store writes: ordinary writes in the hot lane, a whole chunk in the slot lane.
func TestAnAcknowledgedWholeChunkIsNotHiddenByAWriteDroppedBefore(t *testing.T) {
	oldOverNew(t, disklog.Hot, func(h *harness) { h.put(disklog.Hot, h.whole(5, 20, chunkData(5, 20))) })
}

func oldOverNew(t *testing.T, lane disklog.Stream, newWrite func(h *harness)) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 4096, 12, cfg)
	for i := uint32(1); i <= 3; i++ {
		h.put(lane, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	three := placesOf(h)[h.log.DurableLSN()]
	if lane == disklog.Cold {
		checkpointAt(t, h, 2)
	} else { // the round that names the manifest is a whole chunk's, so chunk 3's record stays the hot lane's newest
		if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 2}}); err != nil {
			t.Fatal(err)
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		for i := uint32(0); h.named() != h.log.Manifest(); i++ {
			if i == 8 {
				t.Fatal("the manifest is not named")
			}
			h.put(disklog.Hot, h.whole(50+i, 1, chunkData(50+i, 1)))
		}
	}
	h.submit(lane, h.chunkWrite(4, 0, 1, 4))
	h.submit(lane, h.chunkWrite(5, 0, 1, 5))
	var heads []core.LBA
	for _, p := range h.pending {
		if p.act.Kind == core.ActDiskWrite {
			heads = append(heads, p.act.LBA)
		}
	}
	if len(heads) != 2 {
		t.Fatalf("rounds in flight at %v, want 2", heads)
	}
	h.run() // on the disk this is a cut before either answered: neither header says the other is durable
	h.crashLanding()
	h.disk.FlipBit(heads[0]+1, 7, 1)

	heal := h.failReads(three, heads[1])
	res := h.recover(disklog.ModeOpen)
	t.Logf("first start: %v", res)
	if res.err != nil || res.holds(5) {
		t.Fatalf("first start: %v; want it to open without chunk 5's write", res)
	}
	heal()
	newWrite(h)
	t.Logf("version 20 of the block acknowledged as LSN %d", h.log.DurableLSN())
	h.crashLanding()
	two := h.recover(disklog.ModeOpen)
	t.Logf("second start: %v", two)
	if two.err != nil {
		t.Fatalf("the disk that served is refused: %v", two.err)
	}
	var last uint64
	for _, ev := range two.replayed {
		for _, e := range ev.Entries {
			if (e.Kind == disklog.EntryWrite || e.Kind == disklog.EntrySlot) && e.Chunk == chunkOf(5) {
				t.Logf("  LSN %d delivers version %d", ev.LSN, e.Version)
				last = e.Version
			}
		}
	}
	if last != 20 {
		t.Errorf("the block is at version %d after the start; version 20 was acknowledged, and nothing says it is lost: lost %v, in doubt %v", last, lostLSNs(two), two.doubted)
	}
}

// damaged is block at, of a header longer than a sector, with a byte changed in two of its sectors past the first, so that nothing rebuilds it and it
// reads as one a power cut tore.
func (h *harness) damaged(at core.LBA) []byte {
	b := bytes.Clone(h.disk.Durable(at))
	b[600] ^= 1
	b[core.BlockSize-1] ^= 1
	return b
}

// The newest record a segment is listed with, whose blocks the index sends reads to, has a bad header, and so has the newest record of the log,
// right behind it, for one start. Nothing is lost. Either place may be that of the newest listed, but the second header shows an LSN past the log's end: the
// first stays as it is, and the second never comes back. Where the first reads as zeros and the second not at all, nothing says so, and the disk is refused.
func TestARecordDroppedBehindAHeaderInUseStaysGone(t *testing.T) {
	const refused = "unread behind zeros"
	bad := map[string]func(h *harness, live, dropped core.LBA) (heal func()){
		"damaged": func(h *harness, live, dropped core.LBA) func() {
			h.wrong = map[core.LBA][]byte{live: h.damaged(live), dropped: h.damaged(dropped)}
			return func() { clear(h.wrong) }
		},
		refused: func(h *harness, live, dropped core.LBA) func() {
			fail, wrong := h.failReads(dropped), h.readWrong(make([]byte, core.BlockSize), live)
			return func() { fail(); wrong() }
		},
	}
	for name, fault := range bad {
		for _, lane := range []disklog.Stream{disklog.Hot, disklog.Cold} {
			t.Run(fmt.Sprintf("%s, a write in %d", name, lane), func(t *testing.T) {
				h := slotHarness(t, 1024, 12, testConfig(0))
				h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
				h.put(disklog.Cold, h.chunkWrite(2, 0, 120, 2))
				live := placesOf(h)[2]
				checkpointAt(t, h, 2)
				h.put(disklog.Cold, h.chunkWrite(4, 0, 120, 4))
				last := h.log.DurableLSN()
				h.crashLanding()
				h.inUse = []core.LBA{live}
				was := bytes.Clone(h.disk.Durable(live))
				heal := fault(h, live, placesOf(h)[last])
				res := h.recover(disklog.ModeOpen)
				if name == refused {
					if heal(); res.err == nil || !h.reopen().holds(4) {
						t.Fatalf("%v; want the disk refused, and LSN %d there once it reads well", res, last)
					}
					return
				}
				if res.err != nil || res.durable != last-1 {
					t.Fatalf("start 1: %v; want the log to end at %d", res, last-1)
				}
				if !bytes.Equal(h.disk.Durable(live), was) {
					t.Fatal("start 1 wrote over the header of a record the index sends reads to")
				}
				h.put(lane, h.chunkWrite(90, 0, 1, 90))
				heal()
				h.openWithout(4, 90, 1)
			})
		}
	}
}

// Two rounds were in flight in one lane. The header of the first reads as damaged, and a data block of the second fails its reads, so that one is
// marked in doubt, and the lane goes on behind it. The first lies in front of the mark, and does not come back beside the write that got its LSN.
func TestARecordDroppedInFrontOfAMarkStaysGone(t *testing.T) {
	for name, read := range map[string]func(h *harness, at core.LBA) []byte{
		"damaged": (*harness).damaged,
		"zeros":   func(*harness, core.LBA) []byte { return make([]byte, core.BlockSize) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 1024, 12, cfg)
			for i := range uint32(3) {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.submit(disklog.Hot, h.chunkWrite(3, 0, 120, 4))
			h.submit(disklog.Hot, h.chunkWrite(4, 0, 1, 5))
			h.run()
			at := placesOf(h)
			h.crashLanding()
			heal, wrong := h.failReads(at[5]+1), h.readWrong(read(h, at[4]), at[4])
			if res := h.reopen(); res.durable != 3 || !res.doubts(4) {
				t.Fatalf("start 1: %v; want the log to end at 3 and chunk 4 in doubt", res)
			}
			h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
			heal()
			wrong()
			h.openWithout(3, 90, 1)
		})
	}
}

func (r *recovered) doubts(idx uint32) bool {
	return slices.ContainsFunc(r.doubted, func(e disklog.Entry) bool { return e.Chunk == chunkOf(idx) })
}

// The header and a data block of a record the index sends reads to fail their reads for one start, and so does the header right behind them,
// whose record is lost. The data block passes for no place of the lost record: the start writes over the one that held it alone.
func TestDataInUsePassesForNoPlaceOfALostRecord(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 3, 2))
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.crashLanding()
	h.inUse = []core.LBA{at[2], at[2] + 1, at[2] + 2, at[2] + 3}
	head, data := bytes.Clone(h.disk.Durable(at[2])), bytes.Clone(h.disk.Durable(at[2]+2))
	heal := h.failReads(at[2], at[2]+2, at[3])
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d: %v; want LSN 3 alone lost", start, res)
		}
		if !bytes.Equal(h.disk.Durable(at[2]), head) || !bytes.Equal(h.disk.Durable(at[2]+2), data) {
			t.Fatalf("start %d wrote over blocks the index sends reads to", start)
		}
		h.crashLanding()
		heal()
	}
}

// Two records lie in the cold lane, and the hot lane holds LSN 3. For one start neither header of the cold lane reads, and the drive returns zeros for LSN 3's.
// All that start can tell is that LSN 3 is lost and that one of the cold lane's places may have held it. Both read well later, and show that neither
// did: the disk opens all the same, and LSN 3 stays lost.
func TestARecordGivenUpAtAPlaceThatNeverHeldItStaysLost(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.crashLanding()
	h.inUse = []core.LBA{at[1], at[1] + 1}
	fail, wrong := h.failReads(at[1], at[2]), h.readWrong(make([]byte, core.BlockSize), at[3])
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d: %v; want LSN 3 lost", start, res)
		}
		if start == 1 {
			h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
		}
		h.crashLanding()
		fail()
		wrong()
	}
}

// The index was written at LSN 1 and sends reads to a block of a segment the cleaner freed since, which the cold lane then opened again. The header of the first record
// there, which lies at that very block, reads as the start looks at the segment and fails its reads while it replays, so that LSN 2 is lost. What the index
// says is of the segment's earlier use: the disk opens, and LSN 2 does not come back.
func TestAnIndexOlderThanASegmentsUseKeepsNoRecordInIt(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
	at := placesOf(h)
	checkpointAt(t, h, 1)
	h.crashLanding()
	h.inUse = []core.LBA{at[2]}
	heal := h.failReads(at[2])
	down := h.failWhen
	h.failWhen = func(a core.Action) core.DiskError {
		if h.rec == nil || !h.rec.Replaying() {
			return core.DiskOK
		}
		return down(a)
	}
	for start := 1; start <= 3; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{2}) {
			t.Fatalf("start %d: %v; want LSN 2 alone lost", start, res)
		}
		h.crashLanding()
		heal()
	}
}

// As above, but the header of the first record of the segment fails its reads all through the start, so nothing in the segment says that its use is
// newer than the index. The records in front of it in the lane do: they are newer than all the index holds.
func TestAnIndexOlderThanTheLaneInFrontKeepsNoRecordInIt(t *testing.T) {
	h := slotHarness(t, 256, 12, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	checkpointAt(t, h, 1)
	h.put(disklog.Cold, h.chunkWrite(2, 0, 120, 2))
	h.put(disklog.Cold, h.chunkWrite(3, 0, 120, 3))
	h.put(disklog.Cold, h.chunkWrite(4, 0, 120, 4))
	lost := h.log.DurableLSN()
	at := placesOf(h)[lost]
	if at%core.LBA(h.geo.SegmentBlocks) != 1 {
		t.Fatalf("LSN %d lies at block %d; want the first record of a segment", lost, at)
	}
	h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	h.crashLanding()
	h.inUse = []core.LBA{at}
	heal := h.failReads(at)
	for start := 1; start <= 3; start++ {
		if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{lost}) {
			t.Fatalf("start %d: %v; want LSN %d alone lost", start, res, lost)
		}
		h.crashLanding()
		heal()
	}
}

// The two newest records of a segment, whose blocks the index sends reads to, each have a header that reads as damaged for one start. Nothing is lost. By the log
// alone the second place could hold a record past its end, or the newest the manifest lists: the start writes over neither.
func TestTwoHeadersInUseThatReadDamagedAreLeftAlone(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	for i := uint32(1); i <= 3; i++ {
		h.put(disklog.Cold, h.chunkWrite(i, 0, 120, uint64(i)))
	}
	at := placesOf(h)
	checkpointAt(t, h, 3)
	h.crashLanding()
	h.inUse = []core.LBA{at[2], at[3]}
	was := h.image(nil)
	h.wrong = map[core.LBA][]byte{at[2]: h.damaged(at[2]), at[3]: h.damaged(at[3])}
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(lostLSNs(res)) > 0 {
		t.Fatalf("%v; want the disk open and nothing lost", res)
	}
	for i, l := range was.at {
		if (l == at[2] || l == at[3]) && !bytes.Equal(h.disk.Durable(l), was.blocks[i]) {
			t.Errorf("the start wrote over the header at %d, which the index sends reads to", l)
		}
	}
}

// The newest record is the first of a segment opened since the manifest. For one start the segment's header and that record's fail their reads, beside
// the header of a lost record. Nothing on the disk says what the segment is: the start opens, as the loss covers what was there, and the record does not come
// back, whether the next start reads all well or the segment's header still fails.
func TestTheRecordOfASegmentWhoseStartIsUnreadStaysGone(t *testing.T) {
	for _, headerStays := range []bool{false, true} {
		h, at := besideLost(t)
		i := uint32(10)
		put := func() (uint64, core.LBA) {
			h.put(disklog.Hot, h.chunkWrite(i, 0, 120, uint64(i)))
			i++
			lsn := h.log.DurableLSN()
			return lsn, placesOf(h)[lsn]
		}
		first, head := put()
		for uint64(head)%uint64(h.geo.SegmentBlocks) != 1 {
			first, head = put()
		}
		h.crashLanding()
		heal := h.failReads(at[3], head-1, head)
		for start := 1; start <= 4; start++ {
			want := first - 1 + uint64(max(start-2, 0))
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != want || !slices.Equal(lostLSNs(res), []uint64{3}) {
				t.Fatalf("header stays %v, start %d: %v; want LSN 3 lost and the log up to %d", headerStays, start, res, want)
			}
			if start > 1 {
				put()
			}
			h.crashLanding()
			heal()
			if headerStays && start == 1 {
				heal = h.failReads(head - 1)
			}
		}
	}
}

// LSN 1 lies behind the replay point and no index reads it. For two starts its header fails its reads, and for the first its one block of data does and the
// header of LSN 2 reads as damaged. The power goes in the first start, and at times in the second, any one of the blocks not yet flushed landing, so the block of data
// may hold a dead header. The next start, where it opens, takes writes. When LSN 1's header reads well again, what that one called lost still is, and the disk opens.
func TestADeadHeaderInsideAnOlderRecordKeepsItsWord(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 120, 2))
	h.put(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	at := placesOf(h)
	checkpointAt(t, h, 1)
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.crashLanding()
	im, damaged := h.image(nil), h.damaged(at[2])
	lost := 0
	opens := func() {
		clear(h.wrong)
		heal := h.failReads(at[1])
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			return
		}
		if len(lostLSNs(res)) > 0 {
			lost++
		}
		h.put(disklog.Cold, h.chunkWrite(90, 0, 1, 90))
		h.put(disklog.Cold, h.chunkWrite(91, 0, 1, 91))
		heal()
		h.openWithout(99, 90, 2)
	}
	for _, one := range h.cutOnce(im, func() {
		h.failReads(at[1], at[1]+1)
		h.wrong = map[core.LBA][]byte{at[2]: damaged}
	}) {
		h.load(one.im)
		opens()
		for _, two := range h.cutOnce(one.im, func() {
			clear(h.wrong)
			h.failReads(at[1])
		}) {
			h.load(two.im)
			opens()
		}
	}
	if lost == 0 {
		t.Fatal("no cut start had the next call a record lost")
	}
}

// The manifest holds two indexes: the store's, of LSN 4, and a replica's, which needs LSNs 2 to 4 again. For one start the header of LSN 1 fails its reads,
// which no index needs, and that of LSN 2 reads as zeros. LSN 2 is lost, to LSN 1's place for all the start can tell, and the store's index covers it, so
// the start writes over no place it may have had, the blank one neither: with it gone, the next start would find no place for LSN 2 and refuse the disk.
// A second record lost at that start, one past the index, changes nothing where it cannot have lain in the blank: it is newer than the record behind that
// one, or its header reads, and only the blob it holds is bad.
func TestALostRecordTheIndexCoversKeepsItsPlace(t *testing.T) {
	const none, newer, blob = "none", "a newer record", "a blob"
	for _, second := range []string{none, newer, blob} {
		t.Run(second, func(t *testing.T) {
			h := slotHarness(t, 1024, 12, testConfig(0))
			index := uint64(4)
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
			if second == blob {
				index = 2
				h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, runOwner, core.BlockSize, 3))
			}
			h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
			h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
			checkpointAt(t, h, index, disklog.CheckpointIndex{Owner: runOwner, ReplayLSN: 1})
			h.put(disklog.Hot, h.chunkWrite(80, 0, 1, 80))
			last := h.log.DurableLSN()
			h.put(disklog.Hot, h.chunkWrite(81, 0, 1, 81))
			at := placesOf(h)
			h.crashLanding()
			lost, unread := []uint64{2}, []core.LBA{at[1]}
			switch second {
			case newer:
				lost, unread = append(lost, last), append(unread, at[last])
			case blob:
				lost, unread = append(lost, 3), append(unread, at[3]+1)
			}
			fail, wrong := h.failReads(unread...), h.readWrong(make([]byte, core.BlockSize), at[2])
			if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), lost) {
				t.Fatalf("start 1: %v; want LSNs %d alone lost", res, lost)
			}
			fail()
			wrong()
			h.crashLanding()
			if res := h.recover(disklog.ModeOpen); res.err != nil {
				t.Fatalf("start 2: the disk that served is refused: %v", res.err)
			}
		})
	}
}

// As above, but the header of LSN 2 is zeros for good, and for one start the header of LSN 1, of 120 blocks the store's index sends reads to, and one of those
// blocks fail their reads. That block holds data, so it is no place LSN 2 may have had, and no other is left: the start refuses the disk. Opened, the
// disk would be refused once the block reads well.
func TestDataInUseIsNoPlaceOfARecordTheIndexCovers(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 120, 1))
	for i := uint32(2); i <= 4; i++ {
		h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	at := placesOf(h)
	checkpointAt(t, h, 4, disklog.CheckpointIndex{Owner: runOwner, ReplayLSN: 1})
	h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
	h.crashLanding()
	for l := at[1]; l <= at[1]+120; l++ {
		h.inUse = append(h.inUse, l)
	}
	h.disk.Put(at[2], make([]byte, core.BlockSize))
	h.failReads(at[1], at[1]+60)
	if res := h.recover(disklog.ModeOpen); res.err == nil {
		t.Fatalf("%v; want the disk refused", res)
	}
}

// Two rounds were in flight in the cold lane at a power cut. The first left nothing, the second, right where it would have ended, is whole. For one start the
// header of the segment does not read, so the start reads the segment in full, and neither does the second's. That start opens without it and gives its LSN
// out again, and the next, which reads all well, does not bring it back.
func TestARoundBehindABlankOfASegmentReadInFullStaysGone(t *testing.T) {
	for _, reads := range []string{"fails", "damaged"} {
		cfg := testConfig(0)
		cfg.CommitDepth = 2
		h := slotHarness(t, 1024, 12, cfg)
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
		at := placesOf(h)
		checkpointAt(t, h, 1)
		h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		h.submit(disklog.Cold, h.chunkWrite(3, 0, 120, 3))
		first := at[1] + 2
		second := first + 2
		h.stepWrites()
		h.disk.Crash(func(_ int, l core.LBA) bool { return l >= second })
		if h.disk.Durable(second) == nil {
			t.Fatalf("nothing landed at %d", second)
		}
		var heal func()
		if reads == "fails" {
			heal = h.failReads(at[1]-1, second)
		} else {
			h.wrong = map[core.LBA][]byte{second: h.damaged(second)}
			heal = h.failReads(at[1] - 1)
		}
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.holds(3) {
			t.Fatalf("%s: %v; want the disk open without chunk 3", reads, res)
		}
		h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
		heal()
		clear(h.wrong)
		h.openWithout(3, 90, 1)
	}
}

// A record is lost, its header not read for one start, or read as zeros. By the disk a block of data of LSN 1, whose own header fails its reads too, could have
// held it as well. The start writes a dead header over that one, and the lane goes on over the record's own place, or that is zeroed. No index reads LSN 1.
// Once its header would read well again, the lost record still is lost, and the disk opens.
func TestADeadHeaderInsideAnOlderRecordAloneKeepsItsWord(t *testing.T) {
	for _, zeros := range []bool{false, true} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		h.put(disklog.Cold, h.chunkWrite(1, 0, 3, 1))
		checkpointAt(t, h, 1)
		h.put(disklog.Hot, h.chunkWrite(2, 0, 120, 2))
		lost := h.log.DurableLSN()
		h.put(disklog.Cold, h.chunkWrite(3, 0, 1, 3))
		at := placesOf(h)
		h.crashLanding()
		bad := []core.LBA{at[1], at[1] + 3, at[lost]}
		if zeros {
			bad = bad[:2]
			h.wrong = map[core.LBA][]byte{at[lost]: make([]byte, core.BlockSize)}
		}
		heal := h.failReads(bad...)
		if res := h.recover(disklog.ModeOpen); res.err != nil || !slices.Equal(lostLSNs(res), []uint64{lost}) {
			t.Fatalf("read as zeros %v: %v; want LSN %d lost", zeros, res, lost)
		}
		h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
		h.put(disklog.Hot, h.chunkWrite(91, 0, 1, 91))
		heal()
		clear(h.wrong)
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); slices.ContainsFunc(res.wrote, func(w string) bool { return strings.HasPrefix(w, fmt.Sprintf("write %d+", at[1])) }) {
			t.Errorf("read as zeros %v: %v; the second start wrote over LSN 1's place again", zeros, res)
		}
		h.openWithout(2, 90, 2)
	}
}

// LSN 1's header reads as zeros, and for one start those of LSN 2 and of what lies behind it in its lane, a round in flight and a free block, fail their
// reads. The power goes at that start's first flush, all it wrote landing but for the block over LSN 2. That one reads well by then, and all that tells of
// LSN 1 lies behind it. The next start takes LSN 2 for no lost record, and a disk that opened once does so again.
func TestAWholeRecordBeforeTheProofOfALossIsNotLost(t *testing.T) {
	cfg := testConfig(0)
	cfg.CommitDepth = 2
	h := slotHarness(t, 1024, 12, cfg)
	h.put(disklog.Hot, h.chunkWrite(1, 0, 3, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
	at := placesOf(h)
	h.submit(disklog.Hot, h.chunkWrite(3, 0, 1, 3))
	h.submit(disklog.Cold, h.chunkWrite(4, 0, 1, 4))
	h.stepWrites()
	h.disk.Crash(func(int, core.LBA) bool { return true })
	h.wrong = map[core.LBA][]byte{at[1]: make([]byte, core.BlockSize)}
	h.failReads(at[2], at[2]+2, at[2]+4)
	if res, cut := h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
		if a.Kind != core.ActDiskFsync || a.Settle {
			return false
		}
		h.disk.Crash(func(_ int, l core.LBA) bool { return l != at[2] })
		return true
	}); !cut {
		t.Fatalf("the first start did not flush: %v", res)
	}
	h.failWhen = nil
	res := h.recover(disklog.ModeOpen)
	if res.err != nil {
		return
	}
	if !res.holds(2) {
		t.Errorf("%v; LSN 2 lies whole at %d and is not replayed", res, at[2])
	}
	h.put(disklog.Hot, h.chunkWrite(90, 0, 1, 90))
	h.openWithout(99, 90, 1)
}

// A segment the manifest lists holds two records behind the replay point, whose blocks the index sends reads to. For one start the segment's header fails its
// reads, so the start reads the segment in full, and the second record's header reads as damaged. That is a place of an acknowledged record, and the start leaves it.
func TestALiveHeaderOfASegmentReadInFullIsLeftAlone(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 120, 2))
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.crashLanding()
	for b := at[1]; b <= at[2]+120; b++ {
		h.inUse = append(h.inUse, b)
	}
	was := bytes.Clone(h.disk.Durable(at[2]))
	h.wrong = map[core.LBA][]byte{at[2]: h.damaged(at[2])}
	h.failReads(at[1] - 1)
	if res := h.recover(disklog.ModeOpen); res.err != nil || !bytes.Equal(h.disk.Durable(at[2]), was) {
		t.Fatalf("%v; want the disk open and the header at %d as it was", res, at[2])
	}
}
