package disklog_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// flip damages the bits of mask in byte at of a header.
type flip struct {
	at   int
	mask byte
}

const (
	lsnByte     = 32
	durableByte = 48
	kindByte    = 56
)

// wantLost restarts twice, wanting each start to report exactly the lost LSNs, replay the rest up to durable, and go on
// from there, then writes and restarts again.
func (h *harness) wantLost(durable uint64, lost ...uint64) {
	h.t.Helper()
	var want []uint64
	for l := uint64(1); l <= durable; l++ {
		if !slices.Contains(lost, l) {
			want = append(want, l)
		}
	}
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil {
			h.t.Fatalf("start %d: %v", start, res.err)
		}
		var got []uint64
		for _, l := range res.lostRecords {
			got = append(got, l.LSN)
		}
		if res.durable != durable || !slices.Equal(got, lost) || !slices.Equal(res.lsns(), want) {
			h.t.Fatalf("start %d: replayed %v up to %d, lost %v, doubted %v; want %v up to %d and %v lost", start, res.lsns(), res.durable, got, res.doubted, want, durable, lost)
		}
		if start == 2 {
			h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 200))
			durable++
			want = append(want, durable)
		}
		h.crashLanding()
	}
}

func (h *harness) flipAll(lba core.LBA, flips []flip) {
	for _, f := range flips {
		disklogtest.RotHeader(h.disk, lba, f.at, f.mask)
	}
}

// The header of LSN 5, acknowledged and the log's last, has its LSN field rot, alone or beside another field: the
// record is reported lost, whatever LSN the field reads.
func TestALastHeaderWhoseLSNRottedIsReportedLost(t *testing.T) {
	for name, tc := range map[string]struct {
		blocks uint16
		flips  []flip
	}{
		"an older LSN":                       {1, []flip{{lsnByte, 1}}},
		"a far LSN":                          {1, []flip{{lsnByte + 1, 0xa8}}},
		"LSN 0":                              {1, []flip{{lsnByte, 5}}},
		"two bytes of it":                    {1, []flip{{lsnByte, 1}, {lsnByte + 7, 0x80}}},
		"a header over sectors":              {200, []flip{{lsnByte + 1, 0xa8}}},
		"a far LSN and an entry's kind":      {1, []flip{{lsnByte + 1, 0xa8}, {kindByte, 0x40}}},
		"an older LSN and an entry's kind":   {1, []flip{{lsnByte, 1}, {kindByte, 0x40}}},
		"the durable LSN, its LSN as it was": {1, []flip{{durableByte + 1, 0xa8}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := slotHarness(t, 1024, 8, testConfig(0))
			for i := range uint32(4) {
				h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.put(disklog.Hot, h.chunkWrite(4, 0, tc.blocks, 5))
			h.flipAll(h.lastHeader(), tc.flips)
			h.crashLanding()
			h.wantLost(5, 5)
		})
	}
}

// lastHeader is where the header of the newest durable record lies.
func (h *harness) lastHeader() core.LBA {
	evs := h.eventsOf(disklog.Durable)
	ev := evs[len(evs)-1]
	return h.geo.LBA(ev.Segment, h.record(ev).Record.Offset)
}

// LSN 5's round is torn by a power cut: of its header, which spans two sectors, each lands without the other. It was
// never acknowledged, and nothing is lost or in doubt that a header names; with its data landed and one sector of its
// header alone missing, the record is whole.
func TestATornLastHeaderIsNotReportedLost(t *testing.T) {
	for sectors := range 1 << 2 {
		for _, data := range []bool{false, true} {
			if sectors == 3 {
				continue
			}
			t.Run(fmt.Sprintf("sectors%02b data %v", sectors, data), func(t *testing.T) {
				h := slotHarness(t, 1024, 8, testConfig(0))
				for i := range uint32(4) {
					h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
				}
				at := h.lastHeader() + 2
				h.submit(disklog.Hot, h.chunkWrite(4, 0, 200, 5))
				h.stepWrites()
				h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool {
					return lba == at && sectors&(1<<min(s, 1)) != 0 || lba != at && data
				})
				if sectors == 2 && data {
					h.wantLost(5)
				} else {
					h.wantLost(4)
				}
			})
		}
	}
}

// Two rounds are in flight at commit_depth 2, in one lane or in two, when the power goes.
func TestALastHeaderWhoseLSNRottedAmongRoundsInFlight(t *testing.T) {
	far := []flip{{lsnByte + 1, 0xa8}}
	for name, tc := range map[string]struct {
		four, five []flip
		noFour     bool
		noData     bool
		durable    uint64
		lost       []uint64
	}{
		"4 rots, 5 landed":                      {four: far, durable: 5, lost: []uint64{4}},
		"4 rots twice, 5 landed":                {four: append(far, flip{kindByte, 0x40}), durable: 5, lost: []uint64{4}},
		"5 rots, 4 landed":                      {five: far, durable: 5, lost: []uint64{5}},
		"both rot":                              {four: far, five: far, durable: 5, lost: []uint64{4, 5}},
		"5 rots, 4 never landed":                {five: far, noFour: true, durable: 3},
		"5 rots but in its LSN, 4 never landed": {five: []flip{{kindByte, 0x40}}, noFour: true, durable: 3},
		"5 rots twice, 4's data never landed":   {five: append(far, flip{kindByte, 0x40}), noData: true, durable: 3},
		"5 rots to 4, its place, 4 landed":      {five: []flip{{lsnByte, 1}}, durable: 5, lost: []uint64{5}},
	} {
		for _, second := range []disklog.Stream{disklog.Hot, disklog.Cold} {
			t.Run(fmt.Sprintf("%s, stream %v", name, second), func(t *testing.T) {
				cfg := testConfig(0)
				cfg.CommitDepth = 2
				h := slotHarness(t, 1024, 8, cfg)
				h.put(disklog.Hot, h.chunkWrite(0, 0, 2, 1))
				h.put(second, h.chunkWrite(1, 0, 2, 2))
				h.put(disklog.Hot, h.chunkWrite(2, 0, 2, 3))
				var at [2]core.LBA
				for i, s := range []disklog.Stream{disklog.Hot, second} {
					n := len(h.pending)
					h.submit(s, h.chunkWrite(uint32(3+i), 0, 2, uint64(4+i)))
					j := slices.IndexFunc(h.pending[n:], func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })
					if at[i] = h.pending[n+j].act.LBA; uint64(at[i])%uint64(h.geo.SegmentBlocks) == 0 {
						at[i]++
					}
				}
				h.stepWrites()
				h.disk.Crash(func(_ int, lba core.LBA) bool {
					return !(tc.noFour && lba == at[0]) && !((tc.noFour || tc.noData) && (lba == at[0]+1 || lba == at[0]+2))
				})
				h.flipAll(at[0], tc.four)
				h.flipAll(at[1], tc.five)
				h.wantLost(tc.durable, tc.lost...)
			})
		}
	}
}

// LSN 4's header rots in its LSN and an entry, in one lane, and LSN 5's is torn, in the other: 4 is lost, and its lane
// leaves its header alone, so a start after more rounds finds it lost again. The scan reaches the torn header first.
func TestARottedHeaderIsTheLostRecordsBesideATornOne(t *testing.T) {
	for _, four := range []disklog.Stream{disklog.Hot, disklog.Cold} {
		t.Run(fmt.Sprintf("stream %v", four), func(t *testing.T) {
			cfg := testConfig(0)
			cfg.CommitDepth = 2
			h := slotHarness(t, 1024, 8, cfg)
			five := disklog.Hot + disklog.Cold - four
			h.put(five, h.chunkWrite(0, 0, 1, 1))
			torn := h.lastHeader() + 2
			h.put(four, h.chunkWrite(1, 0, 1, 2))
			h.put(four, h.chunkWrite(2, 0, 1, 3))
			h.submit(four, h.chunkWrite(3, 0, 1, 4))
			rotted := h.pending[slices.IndexFunc(h.pending, func(p pendingIO) bool { return p.act.Kind == core.ActDiskWrite })].act.LBA
			h.submit(five, h.chunkWrite(4, 0, 200, 5))
			h.stepWrites()
			h.disk.CrashSectors(func(_ int, lba core.LBA, s int) bool { return lba < torn || lba >= torn+202 || lba == torn && s == 0 })
			h.flipAll(rotted, []flip{{lsnByte + 1, 0xa8}, {kindByte, 0x40}})
			h.wantLost(4, 4)
		})
	}
}

// The cold lane's last header, of LSN 3, rots in its LSN and an entry and is reported lost. The hot lane goes on, a
// checkpoint passes it, and the cold lane writes nothing more: no later start takes it for the log's next record.
func TestAnOldRottenHeaderInAnIdleLaneIsLostOnce(t *testing.T) {
	h := slotHarness(t, 1024, 8, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 2))
	h.put(disklog.Cold, h.chunkWrite(2, 0, 1, 3))
	h.flipAll(h.lastHeader(), []flip{{lsnByte + 1, 0xa8}, {kindByte, 0x40}})
	h.crashLanding()
	if res := h.reopen(); res.err != nil || res.lost != 3 {
		t.Fatalf("start 1: %v, lost %d, want 3", res.err, res.lost)
	}
	for i := range uint32(4) {
		h.put(disklog.Hot, h.chunkWrite(10+i, 0, 1, uint64(10+i)))
	}
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	for start := 2; start <= 4; start++ {
		last := h.log.DurableLSN()
		h.crashLanding()
		if res := h.reopen(); res.err != nil || res.lost != 0 || res.durable != last {
			t.Fatalf("start %d: %v, lost %d, durable %d, want nothing lost up to %d", start, res.err, res.lost, res.durable, last)
		}
	}
}
