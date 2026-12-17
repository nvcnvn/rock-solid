package disklog_test

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// The cold lane's segment has nothing live and every durable record of it is behind the replay floor. One
// round appends to it and the next opens another segment, both in flight: freed now, the segment is opened
// again under the first round's write, acknowledged meanwhile.
func TestASegmentARoundInFlightAppendsToIsNotFreed(t *testing.T) {
	cfg := testConfig(128)
	cfg.CommitDepth = 2
	h := slotHarness(t, core.BlocksPerChunk, 24, cfg)
	h.submit(disklog.Hot, h.write(1, 1, 1))
	h.run()
	var seg uint32
	for i := range uint64(8) {
		h.submit(disklog.Cold, h.write(7, 120, 100+i))
		h.run()
		ds := h.eventsOf(disklog.Durable)
		seg = ds[len(ds)-1].Segment
	}
	h.checkpointRuns(nil, 0)
	h.nameManifest()
	u, _ := h.log.Usage(seg)
	if err := h.log.AddLive(seg, -int(u.Live)); err != nil {
		t.Fatal(err)
	}
	h.submit(disklog.Cold, h.chunkWrite(8, 0, 40, 200))
	h.submit(disklog.Cold, h.write(9, 120, 201))
	lba := h.pending[0].act.LBA + 1
	if h.log.InFlight() != 2 || uint32(uint64(lba)/core.BlocksPerChunk) != seg {
		t.Fatalf("%d rounds in flight, the first at LBA %d; want 2, the first in segment %d", h.log.InFlight(), lba, seg)
	}
	if h.log.Free(&h.ctx, seg, &h.out) != nil {
		return
	}
	h.absorb()
	h.run()
	want := blockData(chunkOf(8), 200, 0)
	for i := range uint64(100) {
		if !bytes.Equal(h.read(lba, 1), want) {
			u, _ := h.log.Usage(seg)
			t.Fatalf("segment %d, counting %d live blocks, was opened again over an acknowledged write", seg, u.Live)
		}
		h.submit(disklog.Hot, h.write(1, 100, 300+i))
		h.run()
	}
	t.Fatal("the segment was freed under a round in flight")
}
