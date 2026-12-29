package disklog_test

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// besideLost is the cold lane's LSNs 1 to 3 side by side, behind a checkpoint whose base is 3 and whose index holds what the log wrote up to LSN 2,
// and one more write behind them in the hot lane.
func besideLost(t *testing.T) (*harness, map[uint64]core.LBA) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	for i := uint32(1); i <= 3; i++ {
		h.put(disklog.Cold, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
	h.crashLanding()
	h.inUse = []core.LBA{at[1], at[2]}
	return h, at
}

// For one start a link error fails the reads of the headers of LSN 2, which the index sends readers to, and of LSN 3 right behind it, which is lost.
// The disk cannot tell the two places apart. The start leaves LSN 2's header alone, and LSN 3 stays lost once both read well.
func TestAHeaderInUseBesideALostOneIsLeftAlone(t *testing.T) {
	h, at := besideLost(t)
	was := bytes.Clone(h.disk.Durable(at[2]))
	heal := h.failReads(at[2], at[3])
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3}) {
			t.Fatalf("start %d: %v; want LSN 3 alone lost", start, res)
		}
		if !bytes.Equal(h.disk.Durable(at[2]), was) {
			t.Fatalf("start %d wrote over the header of LSN 2, which the index sends reads to", start)
		}
		h.crashLanding()
		heal()
	}
}

// As above, but LSN 3's header reads as zeros, so the one place that may have held it is of LSN 2: the start refuses the disk and writes nothing.
func TestALostRecordWhoseOnlyPlaceIsInUseRefusesTheDisk(t *testing.T) {
	h, at := besideLost(t)
	h.disk.Put(at[3], make([]byte, core.BlockSize))
	im := h.image(nil)
	heal := h.failReads(at[2])
	if res := h.recover(disklog.ModeOpen); res.err == nil {
		t.Fatalf("%v; want the disk refused", res)
	}
	heal()
	if now := h.image(nil); !reflect.DeepEqual(now, im) {
		t.Fatal("the refused start wrote to the disk")
	}
}

// As above, but for one start LSN 2's header reads as damaged, and LSN 3's as zeros, so that the first is the only place LSN 3 may have had. That start cannot
// tell a misread from a rotted header, and writing over it would cost the readers of LSN 2's blocks theirs: it refuses the disk and writes nothing, and
// the next one finds every record.
func TestADamagedHeaderInUseIsNoPlaceOfALostRecord(t *testing.T) {
	h, at := besideLost(t)
	bad := bytes.Clone(h.disk.Durable(at[2]))
	for _, off := range []int{70, 1500, 3000} {
		bad[off] ^= 0x5a
	}
	h.wrong = map[core.LBA][]byte{at[2]: bad, at[3]: make([]byte, core.BlockSize)}
	var corrupt *disklog.CorruptError
	if res := h.recover(disklog.ModeOpen); !errors.As(res.err, &corrupt) || corrupt.LSN != 3 || len(res.wrote) > 0 {
		t.Fatalf("%v; want the disk refused for LSN 3 and nothing written", res)
	}
	clear(h.wrong)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err != nil || len(lostLSNs(res)) > 0 {
		t.Fatalf("%v; want the disk open with nothing lost", res)
	}
}

// An index that holds what the log wrote up to LSN 2 for certain may hold LSN 3 too, and send reads to it. The headers of both rot, so
// nothing bounds what the second place held, but its header still reads as LSN 3's. It is of no other record, so each start opens, says LSN 3 is lost, and
// leaves both headers as they are.
func TestALostRecordTheIndexSendsReadsToIsLostAtEachStart(t *testing.T) {
	h, at := besideLost(t)
	h.inUse = append(h.inUse, at[3])
	disklogtest.RotHeader(h.disk, at[2], 60, 1)
	disklogtest.RotHeader(h.disk, at[3], 60, 1)
	was := h.disk.Read(at[2], uint64(at[3]+1-at[2]))
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{3}) || res.holds(3) {
			t.Fatalf("start %d: %v; want LSN 3 alone lost", start, res)
		}
		if !bytes.Equal(h.disk.Read(at[2], uint64(at[3]+1-at[2])), was) {
			t.Fatalf("start %d wrote over a header that the index sends reads to", start)
		}
		h.put(disklog.Hot, h.chunkWrite(10+uint32(start), 0, 1, 1))
		h.crashLanding()
	}
}

// As above, but the header fails its read, or its second block does, or it reads as LSN 2's: the next start may read it whole, or it may be of another record
// that the index sends reads to. So the start refuses the disk.
func TestALostRecordWhosePlaceInUseMayBeAnothersRefusesTheDisk(t *testing.T) {
	for _, c := range []struct {
		name string
		hurt func(h *harness, at core.LBA)
	}{
		{"fails its read", func(h *harness, at core.LBA) { h.failReads(at) }},
		{"its second block fails its read", func(h *harness, at core.LBA) { h.failReads(at + 1) }},
		{"reads as LSN 2's", func(h *harness, at core.LBA) {
			disklogtest.RotHeader(h.disk, at, lsnByte, 1)
			disklogtest.RotHeader(h.disk, at, 60, 1)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 1024, 12, testConfig(0))
			h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
			h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
			for i := range uint16(180) {
				h.submit(disklog.Cold, h.chunkWrite(3, i, 1, 3)) // all wait for LSN 2, and go out in one record, whose header takes two blocks
			}
			h.run()
			at := placesOf(h)
			checkpointAt(t, h, 2)
			h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
			h.crashLanding()
			h.inUse = []core.LBA{at[1], at[2], at[3], at[3] + 1}
			disklogtest.RotHeader(h.disk, at[2], 60, 1)
			c.hurt(h, at[3])
			im := h.image(nil)
			if res := h.recover(disklog.ModeOpen); res.err == nil {
				t.Errorf("%v; want the disk refused", res)
			}
			if now := h.image(nil); !reflect.DeepEqual(now, im) {
				t.Error("the refused start wrote to the disk")
			}
		})
	}
}

// LSN 3 holds 180 writes, so its header is two blocks long, and the index sends reads to it. For one start its second block fails its reads, so the first does not
// decode, but the disk may hold the header whole. The header of the record behind it, which is lost, fails its reads, or reads as zeros, which leaves LSN 3's
// as the only place that may have held it. The start leaves LSN 3's header alone and opens, or refuses the disk.
func TestAHeaderInUseWhoseSecondBlockFailsItsReadsIsLeftAlone(t *testing.T) {
	for _, only := range []bool{false, true} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		h.put(disklog.Cold, h.chunkWrite(1, 0, 1, 1))
		h.submit(disklog.Cold, h.chunkWrite(2, 0, 1, 2))
		for i := range uint16(180) {
			h.submit(disklog.Cold, h.chunkWrite(3, i, 1, 3)) // all wait for LSN 2, and go out in one record
		}
		h.run()
		h.put(disklog.Cold, h.chunkWrite(4, 0, 1, 4))
		at := placesOf(h)
		if hdr, err := h.headerAt(at[3]); err != nil || hdr.Layout.HeaderBlocks != 2 || len(hdr.Entries) != 180 || h.acked() != 4 {
			t.Fatalf("LSN 3's header: %d blocks, %d entries, %v; want 2 and 180", hdr.Layout.HeaderBlocks, len(hdr.Entries), err)
		}
		checkpointAt(t, h, 3)
		h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
		h.crashLanding()
		h.inUse = []core.LBA{at[1], at[2], at[3], at[3] + 1}
		was := bytes.Clone(h.disk.Durable(at[3]))
		bad := []core.LBA{at[3] + 1, at[4]}
		if only {
			h.disk.Put(at[4], make([]byte, core.BlockSize))
			bad = bad[:1]
		}
		h.failReads(bad...)
		res := h.recover(disklog.ModeOpen)
		if only != (res.err != nil) || !only && !slices.Equal(lostLSNs(res), []uint64{4}) {
			t.Errorf("no other place %v: %v", only, res)
		}
		if !bytes.Equal(h.disk.Durable(at[3]), was) {
			t.Errorf("no other place %v: %v wrote over the header of LSN 3, which the index sends reads to", only, res)
		}
	}
}

// The header of the manifest's record, always past the replay point, reads as the start loads the manifest and fails while it replays, or that and the first
// block of the manifest do, also of a manifest that lies behind another in its lane. Every start needs both, so they stay.
func TestTheManifestsRecordKeepsAHeaderThatFailsOnceTheLogReplays(t *testing.T) {
	for i := range 4 {
		h, _ := besideLost(t)
		blocks := i%2 + 1
		if i >= 2 {
			checkpointAt(t, h, 2)
			h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
			h.crashLanding()
		}
		pos := h.log.Manifest()
		at := h.geo.LBA(pos.Segment, pos.Block)
		was := bytes.Clone(h.read(at, 2))
		fails := h.failReads([]core.LBA{at, at + 1}[:blocks]...)
		down := h.failWhen
		h.failWhen = func(a core.Action) core.DiskError {
			if h.rec == nil || !h.rec.Replaying() {
				return core.DiskOK
			}
			return down(a)
		}
		for start := 1; start <= 2; start++ {
			res := h.recover(disklog.ModeOpen)
			if res.err != nil || !slices.Contains(res.lsns(), pos.LSN+1) {
				t.Fatalf("case %d, start %d: %v", i, start, res)
			}
			if !bytes.Equal(h.read(at, 2), was) {
				t.Fatalf("case %d, start %d, %v, wrote over the manifest's record", i, start, res)
			}
			h.crashLanding()
			fails()
		}
	}
}

// Three manifests lie end to end, and the disk starts from the second, as no segment header names the third yet. The first is lost in turn with the third,
// each past the replay point. No start needs a block of either, so the disk opens, and the record stays lost once its header reads well.
func TestARecordBesideTheManifestsIsInUseByNone(t *testing.T) {
	for _, lost := range []int{0, 2} {
		h := slotHarness(t, 1024, 12, testConfig(0))
		var lsns []uint64
		for i := uint32(1); i <= 3; i++ {
			h.put(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i)))
			if i < 3 {
				checkpointAt(t, h, 1)
			} else if err := errors.Join(h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 1}}), h.log.EndCheckpoint(&h.ctx, &h.out)); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.run()
			lsns = append(lsns, h.log.Manifest().LSN)
		}
		h.put(disklog.Hot, h.chunkWrite(4, 0, 1, 4))
		at := placesOf(h)
		h.crashLanding()
		heal := h.failReads(at[lsns[lost]])
		for start := 1; start <= 3; start++ {
			if res := h.recover(disklog.ModeOpen); res.err != nil || res.manifest.LSN != lsns[1] || !slices.Equal(lostLSNs(res), []uint64{lsns[lost]}) {
				t.Fatalf("manifests %v, start %d: %v; want LSN %d alone lost", lsns, start, res, lsns[lost])
			}
			h.crashLanding()
			heal()
		}
	}
}
