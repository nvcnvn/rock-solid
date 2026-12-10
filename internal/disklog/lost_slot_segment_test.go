package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A slot segment freed with its last slot and opened again by a cold round whose record becomes
// durable and then loses its header: recovery, reading no record there, takes the segment for a
// slot segment, and once the store frees the slot it frees the segment, which the log reuses before
// a checkpoint since the restart, so the next restart finds no hole for the lost LSN and fails.
func TestALostRecordInASlotSegmentOpenedAgainKeepsItsHole(t *testing.T) {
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
	n := len(h.eventsOf(disklog.Durable))
	h.submit(disklog.Cold, h.write(4, 1, 4))
	h.run()
	lost := h.eventsOf(disklog.Durable)[n]
	for i := uint32(5); i < 9; i++ {
		h.submit(disklog.Hot, h.write(i, 1, uint64(i)))
		h.run()
	}
	h.disk.StickyBad(lost.LBA, lost.LBA, sim.DamageRead)
	h.crashLanding()
	if res := h.reopen(); res.lost != lost.LSN {
		t.Fatalf("first restart: lost %d", res.lost)
	}
	if err := h.log.FreeSlot(h.geo.SlotLBA(2, 0), &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	for i := uint32(0); ; i++ {
		if i == 3000 {
			t.Fatal("segment 2 never reused")
		}
		k := h.submit(disklog.Cold, h.write(20+i%50, 1, uint64(100+i)))
		h.run()
		if h.durableOf(k).Segment == 2 {
			break
		}
	}
	h.crashLanding()
	res := h.recover(disklog.ModeOpen)
	if res.err != nil || res.lost != lost.LSN {
		t.Fatalf("second restart: %v, lost %d, want %d", res.err, res.lost, lost.LSN)
	}
}
