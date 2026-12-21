package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A relog goes ahead of the items queued before it on both hot lanes, which stay unstarted until
// their rounds and keep their submit order between the lanes.
func TestARelogGoesAheadOfQueuedItems(t *testing.T) {
	h := slotHarness(t, 2*core.BlocksPerChunk, 64, testConfig(0))
	h.log.Hold()
	a := h.submit(disklog.Hot, h.write(0, 1, 1))
	s := h.submit(disklog.Hot, h.whole(1, 2, chunkData(1, 1)))
	b := h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 7, 100, 2))
	r, err := h.log.Relog(&h.ctx, disklog.Item{Entry: disklog.PunchEntry(1, testChunk, 5, 0, core.BlocksPerChunk)}, &h.out)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.log.Unstarted(); got != a {
		t.Fatalf("unstarted %d with %d queued behind relog %d", got, a, r)
	}
	h.log.Release(&h.ctx, &h.out)
	h.absorb()
	h.run()
	var got []disklog.Ticket
	for _, ev := range h.eventsOf(disklog.Durable) {
		got = append(got, ev.Tickets...)
	}
	if want := []disklog.Ticket{r, a, s, b}; !slices.Equal(got, want) {
		t.Fatalf("durable in order %v, want %v", got, want)
	}
}
