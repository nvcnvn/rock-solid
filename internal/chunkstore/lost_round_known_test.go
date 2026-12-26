package chunkstore

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A store with a remote Raft shard. One record holds two client writes and a round of the shard, whose block rots, and a free block past the
// newest record of the slot lane, idle since the first write, fails its reads. The first start halts that one replica and serves, and so does
// each start after it: the record it lost is the only one there ever was to lose.
func TestAStoreThatHaltedAReplicaOverALostRoundOpensAgain(t *testing.T) {
	geo := disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 16}
	r := newRaftRig(t, raftConfig(), geo, 9)
	k := r.shards[0]
	r.chunkWrite(chunk(9), pattern(9, core.ChunkSize))
	r.settle()
	r.chunkWrite(chunk(0), fill(core.BlockSize, 1))
	r.settle()
	r.chunkWrite(chunk(1), fill(core.BlockSize, 2))
	r.chunkWrite(chunk(2), fill(core.BlockSize, 3))
	r.write(k, 2, 300)
	r.settle()
	r.chunkWrite(chunk(3), fill(core.BlockSize, 4))
	r.settle()

	var round, slotEnd core.LBA
	for lba := core.LBA(0); uint64(lba) < r.disk.Blocks(); lba++ {
		b := r.disk.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		at := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		h, err := disklog.DecodeHeader(r.disk.Read(lba, 16), at, uint32(geo.SegmentBlocks)-at.Offset, nil)
		if err != nil {
			continue
		}
		end := lba + core.LBA(h.Layout.Blocks())
		switch kinds := func(want func(disklog.Entry) bool) bool { return slices.ContainsFunc(h.Entries, want) }; {
		case kinds(func(e disklog.Entry) bool { return e.Kind == disklog.EntrySlot }):
			slotEnd = end
		case kinds(func(e disklog.Entry) bool { return e.IsRaft() }) && kinds(func(e disklog.Entry) bool { return e.Kind == disklog.EntryWrite }):
			round = end - 1
		}
	}
	if round == 0 || slotEnd == 0 {
		t.Fatalf("a round beside a write at %d, a slot record to %d; want both", round, slotEnd)
	}
	r.disk.FlipBit(round, 60, 1)
	bad := slotEnd + 300 // past the first MiB of the segment, a bad block in which fails the start
	r.disk.StickyBad(bad, bad, sim.FailIO)

	for start := 1; start <= 3; start++ {
		r.s.Close()
		r.queue, r.timerAt, r.out, r.held = nil, 0, Output{}, nil
		r.pool = sim.NewPool(32<<20, 0)
		r.ctx.Pool = r.pool
		var err error
		if r.s, err = Open(&r.ctx, r.cfg, r.disk.Blocks(), &r.out); err != nil {
			t.Fatal(err)
		}
		r.s.AddRemote(9, 2, 4, disklog.Replica{Group: 10, ID: 2})
		r.take()
		for n := 0; n < settleSteps && (r.step() || r.timerAt != 0); n++ {
			if len(r.queue) == 0 && r.timerAt != 0 {
				r.ctx.Now, r.timerAt = max(r.ctx.Now, r.timerAt), 0
				r.s.OnEvent(&r.ctx, &core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer}, &r.out)
				r.take()
			}
		}
		if err := r.s.Err(); err != nil || !r.s.Serving() || r.s.LostLSN() == 0 {
			t.Fatalf("start %d: serving %v past lost LSN %d, %v; want it to serve past the lost round", start, r.s.Serving(), r.s.LostLSN(), err)
		}
	}
}
