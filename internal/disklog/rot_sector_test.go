package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// sectorDamage is what a rotted sector may read as.
var sectorDamage = map[string]func(r *core.Rand, b []byte){
	"a bit":       func(r *core.Rand, b []byte) { b[r.Below(uint64(len(b)))] ^= 1 << r.Below(8) },
	"zeros":       func(_ *core.Rand, b []byte) { clear(b) },
	"other bytes": func(r *core.Rand, b []byte) { r.Fill(b) },
}

// damageSector has sector s, counted from block lba, read as damage makes it.
func (h *harness) damageSector(r *core.Rand, lba core.LBA, s int, damage func(*core.Rand, []byte)) {
	lba += core.LBA(s * sim.SectorSize / core.BlockSize)
	b := h.read(lba, 1)
	damage(r, b[s*sim.SectorSize%core.BlockSize:][:sim.SectorSize])
	h.disk.Put(lba, b)
}

// manyInARound submits n one-block writes, which share a round once another is in flight, and has them durable.
func (h *harness) manyInARound(n int) disklog.Event {
	h.submit(disklog.Hot, h.chunkWrite(200, 0, 1, 1))
	for i := range n {
		h.submit(disklog.Hot, h.chunkWrite(uint32(201+i), 0, 1, 1))
	}
	h.run()
	evs := h.eventsOf(disklog.Durable)
	return evs[len(evs)-1]
}

// Any one sector of the header of the newest record rots, whatever it reads as: the record was acknowledged, and every start after that
// replays it, none lost and none in doubt. The header lies in one sector, in several, in several blocks. The first sector is the one a
// start cannot tell from one that never landed: gone, it leaves each write of the record in doubt, and never drops one with no word. Once
// a later record names that one durable, its first sector costs nothing either.
func TestARottedSectorOfTheNewestHeaderCostsNothingUnseen(t *testing.T) {
	r := core.NewRand(1)
	for _, n := range []int{1, 20, 90, 120} {
		for _, vouched := range []bool{false, true} {
			h := slotHarness(t, 1024, 8, testConfig(0))
			h.twoBlockWrites(4)
			last := h.manyInARound(n)
			sectors := int(last.HeaderBlocks) * core.BlockSize / sim.SectorSize
			if len(last.Entries) != n || n > 100 && sectors < 16 {
				t.Fatalf("the newest record holds %d entries in %d header sectors, want %d entries", len(last.Entries), sectors, n)
			}
			durable := last.LSN
			if vouched {
				h.put(disklog.Hot, h.write(9, 1, 9))
				durable++
			}
			h.crashLanding()
			sound, im := h.read(last.LBA, uint64(last.HeaderBlocks)), h.image(nil)
			for s := range sectors {
				for name, damage := range sectorDamage {
					h.load(im)
					h.damageSector(r, last.LBA, s, damage)
					kept := true
					for start := range 2 {
						res := h.recover(disklog.ModeOpen)
						inDoubt := res.durable == last.LSN-1 && len(res.doubted) == n
						if kept = res.durable == durable && len(res.doubted) == 0; res.err != nil || res.lost != 0 || !kept && (s != 0 || vouched || !inDoubt) {
							t.Fatalf("%d entries, sector %d of %d reads %s, vouched for %v, start %d: %v, durable %d of %d, lost %d, %d in doubt", n, s, sectors, name, vouched, start, res.err, res.durable, durable, res.lost, len(res.doubted))
						}
					}
					h.disk.Flush()
					if kept && !bytes.Equal(h.read(last.LBA, uint64(last.HeaderBlocks)), sound) {
						t.Fatalf("%d entries, sector %d reads %s: not written back", n, s, name)
					}
					h.disk.Put(last.LBA, sound)
				}
			}
		}
	}
}

// The newest acknowledged round opened its segment, so nothing but the segment's header says that the record behind it landed under one.
// Any one sector of that header's block rots, whatever it reads as and whatever lay in the segment before: the round is kept.
func TestARottedSectorOfTheNewestSegmentHeaderCostsNothing(t *testing.T) {
	r := core.NewRand(4)
	for _, before := range []bool{false, true} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		if before {
			old := make([]byte, 40*core.BlockSize)
			r.Fill(old)
			h.disk.Put(h.geo.LBA(2, 0), old)
		}
		h.put(disklog.Hot, h.write(1, 1, 1))
		h.put(disklog.Cold, h.write(7, 1, 7))
		h.crashLanding()
		at := h.geo.LBA(2, 0)
		sound := h.read(at, 1)
		for s := range core.BlockSize / sim.SectorSize {
			for name, damage := range sectorDamage {
				h.damageSector(r, at, s, damage)
				if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 2 || res.lost != 0 || res.headerless != 0 {
					t.Fatalf("data before %v, sector %d reads %s: %v, durable %d of 2, lost %d, headerless %d", before, s, name, res.err, res.durable, res.lost, res.headerless)
				}
				h.disk.Put(at, sound)
			}
		}
	}
}

// Record 3's header has two damaged sectors, so nothing says how long the record is, and record 4's first sector rotted: the search for the
// next header finds it all the same, and only LSN 3 is lost.
func TestTheSearchPastALostHeaderFindsOneWhoseFirstSectorRotted(t *testing.T) {
	r := core.NewRand(5)
	for name, damage := range sectorDamage {
		h := formatted(t, gib, testConfig(0))
		h.twoBlockWrites(5)
		h.wantHeaders(map[uint64]core.LBA{3: 71, 4: 74})
		disklogtest.RotHeader(h.disk, 71, 60, 1)
		h.damageSector(r, 74, 0, damage)
		h.crashLanding()
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != 5 || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("record 4's first sector reads %s: %v, durable %d, lost %v; want 5 and LSN 3 alone", name, res.err, res.durable, lostLSNs(res))
		}
	}
}

// A record of two header blocks is dropped in doubt and marked. Whichever sector of the mark rots, the next start still reports its
// writes in doubt, and never replays the record: its LSN is given out again.
func TestARottedSectorOfALongMarkKeepsTheDoubt(t *testing.T) {
	r := core.NewRand(2)
	h := slotHarness(t, 1024, 8, testConfig(0))
	h.twoBlockWrites(4)
	last := h.manyInARound(120)
	h.disk.FlipBit(last.LBA+core.LBA(last.HeaderBlocks), 100, 1)
	h.crashLanding()
	if res := h.reopen(); res.durable != last.LSN-1 || len(res.doubted) != 120 || last.HeaderBlocks != 2 {
		t.Fatalf("durable %d, %d in doubt; want %d of %d header blocks dropped in doubt", res.durable, len(res.doubted), last.LSN, last.HeaderBlocks)
	}
	h.disk.Flush()
	mark := h.read(last.LBA, 2)
	for s := range 16 {
		for name, damage := range sectorDamage {
			h.damageSector(r, last.LBA, s, damage)
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.durable != last.LSN-1 || res.lost != 0 || len(res.doubted) != 120 {
				t.Fatalf("sector %d of the mark reads %s: %v, durable %d, lost %d, %d in doubt; want %d and 120", s, name, res.err, res.durable, res.lost, len(res.doubted), last.LSN-1)
			}
			if h.disk.Flush(); !bytes.Equal(h.read(last.LBA, 2), mark) {
				t.Fatalf("sector %d of the mark reads %s: not written back", s, name)
			}
			h.disk.Put(last.LBA, mark)
		}
	}
}

// Every way a power cut can land the sectors of a header in flight: the log opens with nothing lost.
func TestATornHeaderNeverNamesALoss(t *testing.T) {
	r := core.NewRand(3)
	for i := range 200 {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(4)
		old := make([]byte, 40*core.BlockSize)
		if r.Chance(2, 3) {
			r.Fill(old)
		}
		at := h.lastHeader() + 3
		h.disk.Put(at, old)
		h.submit(disklog.Hot, h.write(5, uint16(r.Range(1, 250)), 5))
		h.stepWrites()
		landed, data := r.Below(1<<8), r.Chance(1, 2)
		h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba == at && landed>>s&1 != 0 || lba != at && data })
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.lost != 0 || res.durable < 4 {
			t.Fatalf("case %d, sectors %08b of the header landed, its data %v: %v, durable %d, lost %d", i, landed, data, res.err, res.durable, res.lost)
		}
	}
}

// Rounds of every kind in both lanes, all acknowledged, and then one sector rots among the last three records, headers and data, or in
// the header of the segment the newest lies in. A start replays each round, or reports it lost, or its writes in doubt, or refuses. The one
// exception is the newest round where that holds blobs and a data block of it is damaged, or the first sector of its header reads as other
// bytes altogether: nothing tells it from a round cut short, no doubt covers a blob, and it is dropped.
func TestOneRottedSectorAmongTheLastRecordsIsNeverUnseen(t *testing.T) {
	var kept, lost, doubted, refused, blobs int
	run := func(seed uint64) {
		r := core.NewRand(sim.Salted(seed))
		h := slotHarness(t, 4096, 8, testConfig(0))
		for i := range uint32(r.Range(2, 9)) {
			lane := disklog.Stream(r.Below(2))
			switch r.Below(5) {
			case 0, 4:
				h.put(lane, h.blob(disklog.BlobRaftEntries, 7, int(r.Range(1, 9000)), uint64(i)))
			case 1:
				h.put(disklog.Hot, h.whole(100+i, 1, chunkData(i, 1)))
			case 2:
				h.manyInARound(int(r.Range(1, 130)))
			default:
				h.put(lane, h.write(i, uint16(r.Range(1, 200)), uint64(i)))
			}
		}
		if err := h.allAnswered(nil); err != nil {
			t.Fatal(err)
		}
		evs := h.eventsOf(disklog.Durable)
		h.crashLanding()
		x := evs[len(evs)-1-int(r.Below(uint64(min(len(evs), 3))))]
		newest := x.LSN == evs[len(evs)-1].LSN
		at, sectors := x.LBA, uint64(h.record(x).Layout.Blocks())*8
		if r.Chance(1, 2) {
			sectors = uint64(x.HeaderBlocks) * 8
		}
		if r.Chance(1, 6) {
			at, sectors = h.geo.LBA(x.Segment, 0), 8
		}
		s := int(r.Below(sectors))
		h.damageSector(r, at, s, sectorDamage[[]string{"a bit", "zeros", "other bytes"}[r.Below(3)]])
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			refused++
			return
		}
		blob := newest && at == x.LBA && (s == 0 || s >= int(x.HeaderBlocks)*8) && slices.ContainsFunc(x.Entries, func(e disklog.Entry) bool { return e.Kind == disklog.EntryBlob })
		for _, ev := range evs {
			switch {
			case slices.Contains(res.lsns(), ev.LSN):
				kept++
			case slices.Contains(lostLSNs(res), ev.LSN):
				lost++
			case !slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool { return !slices.Contains(res.doubted, e) }):
				doubted++
			case blob && ev.LSN == x.LSN:
				blobs++
			default:
				t.Fatalf("sector %d from LBA %d, of LSN %d of %d, rotted: LSN %d is dropped with no word; durable %d, lost %v, %d in doubt", s, at, x.LSN, len(evs), ev.LSN, res.durable, lostLSNs(res), len(res.doubted))
			}
		}
	}
	seeds.Run(t, 1, 80, run)
	met := seeds.Meet(t, 81, seeds.For(72, 1920), func() bool { return kept != 0 && lost != 0 && doubted != 0 && blobs != 0 }, run)
	t.Logf("%d rounds kept, %d lost, %d in doubt, %d blob rounds dropped, %d starts refused", kept, lost, doubted, blobs, refused)
	if !met {
		t.Fatal("a kind of outcome was never reached")
	}
}
