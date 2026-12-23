package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A block that reads as other bytes every time ends the wait as one that fails does.
func TestReviewABlockThatNeverReadsTheSameEndsTheWait(t *testing.T) {
	const second = core.Tick(1000 * 1000)
	for _, n := range []int{1, 16} {
		h := slotHarness(t, 1024, 16, testConfig(0))
		for i, blocks := range []uint16{1, 40, 1, 1} {
			h.put(disklog.Hot, h.chunkWrite(uint32(i), 0, blocks, uint64(i+1)))
		}
		first, reads, bit := h.eventsOf(disklog.Durable)[1].LBA, 0, 0
		h.crashLanding()
		h.failWhen = func(a core.Action) core.DiskError {
			for l := first; l < first+core.LBA(n); l++ {
				if a.Kind == core.ActDiskRead && l >= a.LBA && l < a.LBA+core.LBA(a.Len/core.BlockSize) {
					reads++
					bit++
					h.disk.FlipBit(l, 24+bit%16, 1<<(bit%7))
				}
			}
			return core.DiskOK
		}
		from := h.ctx.Now
		res := h.reopen()
		took := h.ctx.Now - from
		if res.err != nil || res.lost != 2 || took > 3*second {
			t.Errorf("%d blocks: lost %d after %d us and %d reads, err %v", n, res.lost, took, reads, res.err)
		}
		t.Logf("%d blocks: %d us, %d reads", n, took, reads)
	}
}

// One lost record may have lain in either of two places, and Overwritten then names it at both, so the node's log says of
// each that it "held" the record.
func TestReviewOneLostRecordIsNamedAtOneBlock(t *testing.T) {
	for _, c := range lostCases() {
		h := c.build(t)
		h.failReads(c.bad...)
		h.crashLanding()
		var rec *disklog.Recovery
		h.plant = func(r *disklog.Recovery) { rec = r }
		res := h.reopen()
		if res.err != nil {
			t.Fatal(res.err)
		}
		if at := rec.Overwritten(); len(at) != len(c.lost) {
			t.Errorf("%s: %d records lost, named given up at %v", c.name, len(c.lost), at)
		}
	}
}

// A record of blobs alone whose header is sound and whose block fails is not written over: its owner halts for as long as it is
// lost, and a later start that reads the block well has the blob again.
func TestReviewALostRecordOfBlobsAloneIsLeftAsItWas(t *testing.T) {
	h := slotHarness(t, 1024, 16, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(0, 0, 1, 1))
	h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
	h.run()
	h.put(disklog.Hot, h.chunkWrite(2, 0, 1, 4))
	at := h.eventsOf(disklog.Durable)[1].LBA
	heal := h.failReads(at + 1)
	h.crashLanding()
	res := h.reopen()
	if len(res.lostRecords) != 1 || !res.lostRecords[0].OnlyBlobs() {
		t.Fatalf("lost %+v; want one record of blobs alone", res.lostRecords)
	}
	h.crashLanding()
	heal()
	if res := h.reopen(); res.lost != 0 {
		t.Errorf("LSN %d is lost for good, though no PG was told of it", res.lost)
	}
}

// A block that gave other bytes at its first two reads and reads well from then on loses nothing.
func TestReviewABlockThatSettlesLosesNothing(t *testing.T) {
	h := rotLog(t)
	h.crashLanding()
	whole, reads := h.read(9, 1), 0
	whole = append([]byte(nil), whole...)
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= 9 && 9 < a.LBA+core.LBA(a.Len/core.BlockSize) {
			reads++
			h.disk.Put(9, whole)
			if reads <= 3 {
				h.disk.FlipBit(9, 24+reads, 1)
			}
		}
		return core.DiskOK
	}
	if res := h.reopen(); res.lost != 0 || res.err != nil {
		t.Errorf("lost %d after %d reads, err %v", res.lost, reads, res.err)
	}
}
