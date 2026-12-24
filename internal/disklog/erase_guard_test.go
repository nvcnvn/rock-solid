package disklog_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// quietHotLane is a log of commit_depth depth whose hot lane's last record, chunk 2's blocks live in the index,
// lies behind the replay floor of a named manifest, and that record's event.
func quietHotLane(t *testing.T, depth int, blocks uint16) (*harness, disklog.Event) {
	cfg := testConfig(128)
	cfg.CommitDepth = depth
	h := slotHarness(t, 4096, 8, cfg)
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	h.submit(disklog.Hot, h.write(2, blocks, 2))
	h.run()
	ds := h.eventsOf(disklog.Durable)
	rec := ds[len(ds)-1]
	h.submit(disklog.Cold, h.write(3, 1, 3))
	h.run()
	h.checkpointRuns(nil, 0)
	for i := 0; h.named() != h.log.Manifest(); i++ {
		h.put(disklog.Cold, h.write(uint32(10+i), 120, uint64(900+i)))
	}
	h.disk.Flush()
	return h, rec
}

// wantKept writes a round to the hot lane and fails the test if it lands on rec's data.
func (h *harness) wantKept(rec disklog.Event, blocks uint16, want []byte) {
	h.t.Helper()
	h.submit(disklog.Hot, h.write(5, blocks, 5))
	h.run()
	if !bytes.Equal(h.read(rec.LBA+core.LBA(rec.HeaderBlocks), uint64(blocks)), want) {
		u, _ := h.log.Usage(rec.Segment)
		h.t.Errorf("the lane's next round wrote over the live data of acknowledged LSN %d, in a segment counting %d live blocks", rec.LSN, u.Live)
	}
}

// One read of an acknowledged record's header, the lane's last and behind the replay floor, comes back with a
// wrong bit. That start writes nothing to the lane, or is cut short; the next reads the header well, and the
// record is whole.
func TestOneBadReadOfAnAcknowledgedHeaderCostsNothing(t *testing.T) {
	for _, cut := range []bool{false, true} {
		h, rec := quietHotLane(t, 1, 4)
		want := bytes.Clone(h.read(rec.LBA+core.LBA(rec.HeaderBlocks), 4))
		disklogtest.RotHeader(h.disk, rec.LBA, 60, 1)
		bad := true
		res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
			if !bad || a.Kind != core.ActDiskFsync || a.Settle {
				return false
			}
			bad = false
			h.disk.Flush()
			if !isZeroBlock(h.read(rec.LBA, 1)) {
				h.disk.FlipBit(rec.LBA, 60, 1)
			}
			return cut
		})
		if res.err != nil {
			t.Fatal(res.err)
		}
		if !cut {
			h.disk.Flush()
			h.reopen()
		}
		if isZeroBlock(h.read(rec.LBA, 1)) {
			t.Errorf("cut %v: recovery zeroed the header of acknowledged LSN %d", cut, rec.LSN)
		}
		h.wantKept(rec, 4, want)
	}
}

// The same header rots for good, in its magic, in its first sector or in a later one: the lane does not go on over
// the data behind it, nor when a round after it in the lane, which a power cut dropped, is found whole.
func TestARottedHeaderBehindTheReplayFloorKeepsItsLiveData(t *testing.T) {
	for _, c := range []struct {
		blocks  uint16
		at      int
		dropped bool
	}{{4, 0, false}, {4, 60, false}, {120, 600, false}, {4, 0, true}, {4, 60, true}, {120, 600, true}} {
		h, rec := quietHotLane(t, 2, c.blocks)
		want := bytes.Clone(h.read(rec.LBA+core.LBA(rec.HeaderBlocks), uint64(c.blocks)))
		if c.dropped {
			h.submit(disklog.Cold, h.write(6, 1, 6))
			h.submit(disklog.Hot, h.write(7, 1, 7))
			end := rec.LBA + core.LBA(rec.HeaderBlocks) + core.LBA(c.blocks)
			for i := len(h.pending) - 1; i >= 0; i-- {
				if h.pending[i].act.Kind == core.ActDiskWrite {
					h.step(i)
				}
			}
			h.crashLanding(end, end+1)
		}
		disklogtest.RotHeader(h.disk, rec.LBA, c.at, 1)
		if res := h.reopen(); c.dropped && res.erased != 1 {
			t.Fatalf("%+v: recovery erased %d records, want the dropped round's", c, res.erased)
		}
		h.wantKept(rec, c.blocks, want)
	}
}

// One read of a header, or of the header of the segment it opened, comes back with a wrong bit: recovery reads it
// again, and neither drops the last acknowledged round nor names it lost.
func TestOneBadReadOfTheLastHeaderDropsNothing(t *testing.T) {
	for _, c := range []struct {
		name   string
		blocks uint16
		// block is the damaged one, from the segment's start, and at the byte.
		block core.LBA
		at    int
	}{{"magic", 4, 1, 0}, {"first sector", 4, 1, 60}, {"later sector", 120, 1, 600}, {"segment header", 4, 0, 60}, {"segment magic", 4, 0, 0}} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(128))
			h.put(disklog.Cold, h.write(1, 1, 1))
			h.put(disklog.Hot, h.write(2, c.blocks, 2))
			h.disk.Flush()
			lba := h.geo.LBA(2, 0) + c.block
			reads := 0
			res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
				if reads == 1 {
					h.disk.FlipBit(lba, c.at, 1)
					reads++
				}
				if reads == 0 && a.Kind == core.ActDiskRead && a.LBA <= lba && lba < a.LBA+core.LBA(a.Len/core.BlockSize) && (c.block == 0 || a.LBA == lba) {
					disklogtest.RotHeader(h.disk, lba, c.at, 1)
					reads++
				}
				return false
			})
			if reads != 2 || res.err != nil || res.durable != 2 || res.lost != 0 || res.headerless != 0 || res.erased != 0 {
				t.Fatalf("%d flips; opened at LSN %d, %v, lost %d, headerless %d, %d erased; want LSN 2 and no loss", reads, res.durable, res.err, res.lost, res.headerless, res.erased)
			}
		})
	}
}

// The header of the newest segment reads as zeros at one start, which marks the round behind it (RSRH), and well
// at the next, so the lane goes on in that segment. 40 rounds later it is gone for good: the log refuses to open,
// as for any damage over more rounds than can be in flight.
func TestRoundsBehindAHeaderlessMarkAreCorruption(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	h.submit(disklog.Cold, h.write(7, 1, 7))
	h.run()
	h.crashLanding()
	header := bytes.Clone(h.read(h.geo.LBA(2, 0), 1))
	h.disk.Put(h.geo.LBA(2, 0), make([]byte, core.BlockSize))
	h.reopen()
	h.disk.Put(h.geo.LBA(2, 0), header)
	h.reopen()
	for i := range uint64(40) {
		h.put(disklog.Cold, h.write(uint32(i), 1, 50+i))
	}
	acked := h.log.DurableLSN()
	h.crashLanding()
	h.disk.Put(h.geo.LBA(2, 0), make([]byte, core.BlockSize))
	if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < acked {
		t.Fatalf("opened at LSN %d of %d acknowledged at commit_depth 1, reporting LSN %d dropped under no header", res.durable, acked, res.headerless)
	}
}

// The header of round 2, behind the replay floor of a named manifest with round 3 after it in its lane, reads wrong
// at one start. That start erases no header a lane appends behind: at the next, round 2 reads whole.
func TestAMisreadHeaderALaterRoundOfItsLaneFollowsIsNotErased(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(128))
	h.put(disklog.Hot, h.write(1, 1, 1))
	h.put(disklog.Hot, h.write(2, 4, 2))
	ds := h.eventsOf(disklog.Durable)
	rec := ds[len(ds)-1]
	h.put(disklog.Hot, h.write(3, 1, 3))
	h.checkpointRuns(nil, 0)
	for i := 0; h.named() != h.log.Manifest(); i++ {
		h.put(disklog.Cold, h.write(uint32(10+i), 120, uint64(900+i)))
	}
	h.disk.Flush()
	disklogtest.RotHeader(h.disk, rec.LBA, 60, 1)
	if res := h.recover(disklog.ModeOpen); res.err != nil {
		t.Fatalf("a start misreading the header of LSN %d behind the replay floor failed: %v", rec.LSN, res.err)
	}
	disklogtest.RotHeader(h.disk, rec.LBA, 60, 1)
	h.record(rec)
}
