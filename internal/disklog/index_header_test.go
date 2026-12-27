package disklog_test

import (
	"bytes"
	"reflect"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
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

// The header of the manifest's record, always past the replay point, reads as the start loads the manifest and fails while it replays. Every start
// needs that record, so its header stays.
func TestTheManifestsRecordKeepsAHeaderThatFailsOnceTheLogReplays(t *testing.T) {
	h, _ := besideLost(t)
	pos := h.log.Manifest()
	at := h.geo.LBA(pos.Segment, pos.Block)
	was := bytes.Clone(h.disk.Durable(at))
	fails := h.failReads(at)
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
			t.Fatalf("start %d: %v", start, res)
		}
		if !bytes.Equal(h.disk.Durable(at), was) {
			t.Fatalf("start %d, %v, wrote over the header of the manifest's record", start, res)
		}
		h.crashLanding()
		fails()
	}
}
