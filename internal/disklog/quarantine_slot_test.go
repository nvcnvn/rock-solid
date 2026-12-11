package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A manifest lists a segment quarantined; the cleaner frees it and a whole chunk's write takes a
// slot at once. The slot lane must not open the freed segment before a manifest listing it free is
// named: a crash then recovers it quarantined, and a slot there would be lost.
func TestAFreedQuarantinedSegmentIsNoSlotUntilAManifestListsItFree(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	for i := range 200 {
		h.put(disklog.Hot, h.write(uint32(i%16), 32, uint64(i+1)))
	}
	b := h.checkpointRuns(nil, 1)
	h.checkpointRuns(b.runs, 0)
	h.nameManifest()
	q := uint32(1)
	for ; q < h.geo.SegmentCount && !h.log.Cleanable(q); q++ {
	}
	if q == h.geo.SegmentCount {
		t.Fatal("no cleanable segment")
	}
	if err := h.log.Quarantine(q); err != nil {
		t.Fatal(err)
	}
	c := h.checkpointRuns(b.runs, 0)
	h.checkpointRuns(c.runs, 0)
	h.nameManifest()
	if !slices.ContainsFunc(h.readManifestAt(h.named()).Segments, func(u disklog.SegmentUsage) bool {
		return u.Segment == q && u.State == disklog.SegmentQuarantined
	}) {
		t.Fatalf("the named manifest does not list segment %d quarantined", q)
	}
	u, _ := h.log.Usage(q)
	if err := h.log.AddLive(q, -int(u.Live)); err != nil {
		t.Fatal(err)
	}
	if err := h.log.Free(&h.ctx, q, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.put(disklog.Hot, h.whole(50, 1, chunkData(50, 1)))
	slots := h.log.SlotsInUse(nil)
	if len(slots) != 1 || uint32(uint64(slots[0])/uint64(h.geo.SegmentBlocks)) == q {
		t.Fatalf("the slot write took %v; want one slot outside freed quarantined segment %d", slots, q)
	}
	h.crashLanding()
	h.reopen()
	if u, _ := h.log.Usage(q); u.State != disklog.SegmentQuarantined || !slices.Equal(h.log.SlotsInUse(nil), slots) {
		t.Fatalf("after the crash segment %d is %+v, slots in use %v; want quarantined and %v", q, u, h.log.SlotsInUse(nil), slots)
	}
}
