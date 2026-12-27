package disklog_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// commit_depth 1. One block of LSN 1, a write of 200, rotted; the first sector of the header of LSN 2, a Raft round, is zeros; the LSN in the header
// of LSN 3 rotted. The first start replays LSN 1, whose other blocks are good, and calls 3 lost. No power is cut. The next start says the same
// of LSN 1 and leaves its header, which the reads of its good blocks check against.
func TestAWriteOneStartReplayedIsNotLostByTheNext(t *testing.T) {
	h := slotHarness(t, 512, 8, testConfig(0))
	h.poolBytes = 12 << 20
	h.put(disklog.Hot, h.chunkWrite(0, 0, 200, 1))
	h.put(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 600, 2))
	h.put(disklog.Hot, h.chunkWrite(2, 0, 200, 3))
	at := placesOf(h)
	h.crashLanding()
	h.disk.FlipBit(at[1]+1, 7, 1)
	two := bytes.Clone(h.disk.Durable(at[2]))
	clear(two[:512])
	h.disk.Put(at[2], two)
	three := bytes.Clone(h.disk.Durable(at[3]))
	three[lsnByte+1] ^= 0xa8
	three[4095] ^= 1
	h.disk.Put(at[3], three)
	was := bytes.Clone(h.disk.Durable(at[1]))
	for start := 1; start <= 3; start++ {
		res := h.recover(disklog.ModeOpen)
		if res.err != nil || slices.Contains(lostLSNs(res), 1) || !slices.Contains(res.lsns(), 1) {
			t.Errorf("start %d: %v; want LSN 1 replayed", start, res)
		}
		if !bytes.Equal(h.disk.Durable(at[1]), was) {
			t.Errorf("start %d wrote over the header of LSN 1", start)
		}
		h.crashLanding()
	}
}

// commit_depth 2, three acknowledged writes, all there is in the log. LSN 1 has a rotted block, the header of LSN 2 rotted past repair, and so did the LSN in that of
// LSN 3, which still names LSN 1 durable. That header lies past the end, and a start erases it, so no start replays LSN 1 on its word: each says the same of it.
func TestAWriteProvedByAHeaderPastTheEndAloneIsTheSameAtEveryStart(t *testing.T) {
	for _, lanes := range []string{"hh", "x"} {
		d := &tornDisk{depth: 2, acked: "www", together: true, lanes: lanes, rot: [3]rotKind{rotData, rotTwo, rotLSN}}
		h, im, ok := d.build(t)
		if !ok {
			t.Fatal("the rounds did not go out together")
		}
		h.load(im)
		var first *recovered
		for start := 1; start <= 3; start++ {
			res := h.recover(disklog.ModeOpen)
			if err := d.judge(res, first, false); err != nil || res.err != nil {
				t.Fatalf("lanes %s, start %d: %v: %v", lanes, start, res, err)
			}
			first = res
			h.crashLanding()
		}
	}
}
