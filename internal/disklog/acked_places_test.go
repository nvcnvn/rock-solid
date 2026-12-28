package disklog_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Four acknowledged records lie in a segment of the cold lane, all behind the replay point, and the index reads none of them, as later writes went over
// what they held. Some of their headers do not read, and the segment's own neither in two cases of three. Any of those places may hold a record the disk
// acknowledged, and the start reports none of them lost, so it writes over no block of them: also where it reports a newer one lost in another lane.
func TestAStartWritesOverNoAcknowledgedRecordItDoesNotReportLost(t *testing.T) {
	const zeros, damaged, later = 0, 1, 2
	for name, bad := range map[string]map[uint64]int{
		"one in front of the newest": {2: damaged},
		"the first":                  {1: damaged},
		"the newest":                 {4: damaged},
		"the newest reads as zeros":  {4: zeros},
		"the newest two":             {3: damaged, 4: damaged},
		"the newest behind one that reads as zeros": {3: zeros, 4: damaged},
		"the newest, its LSN reads past the end":    {4: later},
	} {
		for _, header := range []string{"reads", "is damaged", "is damaged, beside a lost record"} {
			t.Run(name+", the segment's header "+header, func(t *testing.T) {
				cfg := testConfig(0)
				cfg.CommitDepth = 16 // Within that, an LSN and the one it names durable fit each other.
				h := slotHarness(t, 1024, 12, cfg)
				for i := range uint32(4) {
					h.put(disklog.Cold, h.chunkWrite(i+1, 0, 1, uint64(i+1)))
				}
				at := placesOf(h)
				checkpointAt(t, h, 4)
				h.put(disklog.Hot, h.chunkWrite(5, 0, 1, 5))
				var lost []uint64
				if strings.Contains(header, "lost") {
					lost = []uint64{h.log.DurableLSN()}
				}
				for i := range uint32(cfg.CommitDepth) { // The newest shows the one in front of them durable.
					h.put(disklog.Hot, h.chunkWrite(6+i, 0, 1, uint64(6+i)))
				}
				h.crashLanding()
				was := map[core.LBA][]byte{}
				for l := at[1]; l < at[4]+2; l++ {
					was[l] = bytes.Clone(h.disk.Durable(l))
				}
				h.wrong = map[core.LBA][]byte{}
				if header != "reads" {
					h.wrong[at[1]-1] = rotted(h.disk.Durable(at[1]-1), 8, 1)
				}
				for lsn, as := range bad {
					switch h.wrong[at[lsn]] = make([]byte, core.BlockSize); as {
					case damaged:
						h.wrong[at[lsn]] = rotted(h.disk.Durable(at[lsn]), 60, 1)
					case later:
						h.wrong[at[lsn]] = rotted(h.disk.Durable(at[lsn]), lsnByte, 8)
					}
				}
				for _, lsn := range lost {
					h.failReads(placesOf(h)[lsn])
				}
				res := h.recover(disklog.ModeOpen)
				if res.err != nil || !slices.Equal(lostLSNs(res), lost) {
					t.Fatalf("%v; want the disk open with %v lost", res, lost)
				}
				for l, b := range was {
					if !bytes.Equal(h.disk.Durable(l), b) {
						t.Errorf("block %d was written over, of records 1 to 4 at %v; %v", l, at, res)
					}
				}
			})
		}
	}
}

// rotted is block b, which starts with a header, with bits of the byte at off flipped, and its last sector damaged too, so that nothing sets the byte right.
func rotted(b []byte, off int, mask byte) []byte {
	b = bytes.Clone(b)
	b[off] ^= mask
	b[core.BlockSize-1] ^= 1
	return b
}
