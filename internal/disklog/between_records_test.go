package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Cold lane: LSNs 1, 2, 3, 5 side by side in one segment; hot lane: LSN 4. A step checkpoint, whose base is 5, leaves the index's replay LSN at 2.
// For one start a link error fails every read of the headers of LSN 2, which the index holds, and LSN 4. LSN 3 lies right behind LSN 2's place, so
// that place can hide no LSN but 2, and the start must leave it alone.
func TestAHeaderBetweenTwoRecordsStaysWhenALaterOneIsLost(t *testing.T) {
	h := slotHarness(t, 1024, 12, testConfig(0))
	for i := uint32(1); i <= 5; i++ {
		s := disklog.Cold
		if i == 4 {
			s = disklog.Hot
		}
		h.put(s, h.chunkWrite(i, 0, 1, uint64(i)))
	}
	at := placesOf(h)
	checkpointAt(t, h, 2)
	h.crashLanding()
	was := bytes.Clone(h.disk.Durable(at[2]))
	h.failReads(at[2], at[4])
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || !slices.Equal(lostLSNs(res), []uint64{4}) {
		t.Errorf("%v; want LSN 4 alone lost", res)
	}
	if !bytes.Equal(h.disk.Durable(at[2]), was) {
		t.Errorf("the start, which found LSNs %v lost, wrote over the header of LSN 2", lostLSNs(res))
	}
}
