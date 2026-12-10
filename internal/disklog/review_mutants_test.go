package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review of slotseed14 (kills headerUnread without its checkFirst): the slot segment freed after
// the manifest and opened again for the cold lane's acknowledged records 4 to 6, only its header
// failing its read. Block 1, read alone, holds record 4 at NextSeq or more, which keeps the segment
// in the full scan though replay marks it a slot segment; recovery must not end the log at 3.
func TestReviewAReopenedSlotSegmentWithAnUnreadableHeaderIsRead(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.submit(disklog.Hot, h.whole(2, 1, chunkData(2, 1)))
	h.run()
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.submit(disklog.Hot, h.write(3, 1, 3))
	h.run()
	for i := range uint32(3) {
		h.submit(disklog.Cold, h.write(4+i, 1, uint64(4+i)))
		h.run()
	}
	if got := h.segmentHeader(2); got.Stream != disklog.Cold {
		t.Fatalf("segment 2 not opened for the cold records: %+v", got)
	}
	h.disk.StickyBad(h.geo.LBA(2, 0), h.geo.LBA(2, 0), sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < 6 {
		t.Fatalf("acknowledged records 4 to 6 dropped with no error: recovered to LSN %d", res.durable)
	}
}

// Review of slotseed14 (kills dropSlotHeads without its slot == 0): the last record, acknowledged,
// writes a whole chunk to slot 1 of slot segment 2, and block 1 of that slot fails its read. It is
// no segment's block 1, so recovery fails on the read error rather than drop the record.
func TestReviewAnUnreadableBlock1OfTheLastRecordsSlot1FailsRecovery(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.submit(disklog.Hot, h.write(9, 1, 9))
	h.submit(disklog.Hot, h.whole(1, 1, chunkData(1, 1)))
	h.run()
	h.submit(disklog.Hot, h.whole(1, 2, chunkData(1, 2)))
	h.run()
	h.wantSlots(h.geo.SlotLBA(2, 0), h.geo.SlotLBA(2, 1))
	d := h.eventsOf(disklog.Durable)
	last := d[len(d)-1]
	h.disk.StickyBad(h.geo.SlotLBA(2, 1)+1, h.geo.SlotLBA(2, 1)+1, sim.FailIO)
	h.crashLanding()
	if res := h.recover(disklog.ModeOpen); res.err == nil && res.durable < last.LSN {
		t.Fatalf("recovery ended the log at LSN %d with no error; LSN %d was acknowledged", res.durable, last.LSN)
	}
}
