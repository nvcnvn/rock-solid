package disklog_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 2. LSN 2 has a rotted data block and LSN 3, behind it, a rotted header that names LSN 2 durable, so a start calls both lost, and
// writes over the places that may have held them, one of them that of LSN 4, a round in flight half a header of which landed. Wherever a
// power cut ends that start, the next ones call LSN 3 lost, and LSN 2 too unless each of them replays it, and nothing else: LSN 4 was never
// acknowledged.
func TestAStartCutOverALostRecordThatReadsTornLosesNoRoundInFlight(t *testing.T) {
	d := &tornDisk{depth: 2, acked: "ddd", flight: "s", lanes: "hh", land: []int{6}, rot: [3]rotKind{rotNone, rotData, rotSector}}
	h, im, ok := d.build(t)
	if !ok {
		t.Fatal("the rounds did not go out together")
	}
	for stop := 1; stop <= 5; stop++ {
		for landed := range 1 << (stop - 1) {
			h.load(im)
			n := 0
			h.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
				if a.Kind != core.ActDiskWrite && a.Kind != core.ActDiskFsync || a.Settle {
					return false
				}
				if n++; n < stop {
					return false
				}
				h.disk.Crash(func(i int, _ core.LBA) bool { return landed>>i&1 != 0 })
				return true
			})
			lost := []uint64{2, 3}
			for start := 1; start <= 3; start++ {
				res := h.recover(disklog.ModeOpen)
				if start == 1 && slices.Contains(res.lsns(), 2) {
					lost = []uint64{3}
				}
				if res.err != nil || !slices.Equal(lostLSNs(res), lost) || slices.Contains(res.lsns(), 2) == slices.Contains(lost, 2) {
					t.Fatalf("first start cut at its write or flush %d, writes %b before it landed, start %d after it: %v; want LSNs %v lost", stop, landed, start, res, lost)
				}
				h.crashLanding()
			}
		}
	}
}

// commit_depth 2. The headers of the last three records are damaged: two fail their reads, and the third, rotted, alone shows that the first was
// durable, which no later start could find again. The disk is refused, and the error names a block that failed its read, which the operator can
// act on: a restart may read it, or the drive is dying.
func TestALossNoLaterStartCanProveIsRefusedByTheBlockThatFailed(t *testing.T) {
	for _, d := range []*tornDisk{
		{depth: 2, acked: "ddd", together: true, lanes: "x", rot: [3]rotKind{rotUnread, rotUnread, rotSector}},
		{depth: 2, acked: "dbd", together: true, lanes: "hc", rot: [3]rotKind{rotUnread, rotUnread, rotSector}},
	} {
		h, im, ok := d.build(t)
		if !ok {
			t.Fatal("the rounds did not go out together")
		}
		h.load(im)
		res := h.recover(disklog.ModeOpen)
		var unread *disklog.UnreadError
		if !errors.As(res.err, &unread) || !slices.Contains(im.bad, unread.LBA) {
			t.Errorf("%v: %v; want a refusal over one of the blocks %d", d, res, im.bad)
		}
	}
}
