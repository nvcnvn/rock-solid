package disklog_test

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The first record of a segment has a header of two blocks, as a whole chunk's or one of many small writes does, so a start reads on from it
// before replay. One block near it is bad for good. A free one past the log's end, and one of the data, which the records after it prove
// acknowledged, cost the start no record. In the header's second block it costs that record.
func TestABadBlockNearALongHeaderCostsWhatLiesInIt(t *testing.T) {
	for name, c := range map[string]struct {
		bad  core.LBA // from LSN 1's header
		lost []uint64
	}{"the header's second block": {1, []uint64{1}}, "the first data block": {2, nil}, "a later one": {100, nil}, "a free one": {200, nil}} {
		t.Run(name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.log.Hold()
			for i := range uint32(110) {
				h.submit(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.log.Release(&h.ctx, &h.out)
			h.absorb()
			h.run()
			h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 2))
			h.put(disklog.Hot, h.chunkWrite(201, 0, 1, 3))
			first := h.eventsOf(disklog.Durable)[0]
			if first.HeaderBlocks != 2 || first.Block != 1 {
				t.Fatalf("%+v; want a header of two blocks at the head of its segment", first)
			}
			bad := first.LBA + c.bad
			h.crashLanding()
			h.disk.StickyBad(bad, bad, sim.FailIO)
			startsLosing(t, h, 3, 3, c.lost...)
		})
	}
}

// The last block of a record fails its read twice, as a start reads a long header in front of it or the manifest, and then reads well.
// Neither needed it, and replay, which does, reads it itself: nothing is lost. Behind the header it is a Raft round's, behind the manifest the
// next manifest's, which no segment header names yet.
func TestABlockThatFailsBeforeReplayAndReadsWellInItLosesNothing(t *testing.T) {
	for _, behindManifest := range []bool{false, true} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		var rec disklog.Event
		if behindManifest {
			h.put(disklog.Hot, h.chunkWrite(200, 0, 1, 1))
			checkpointAt(t, h, 1)
			first := h.log.Manifest()
			h.events = nil
			if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 1}}); err != nil {
				t.Fatal(err)
			}
			if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.run()
			next := h.log.Manifest()
			for _, ev := range h.eventsOf(disklog.Durable) {
				if ev.LSN == next.LSN {
					rec = ev
				}
			}
			if next.LSN == first.LSN || next.Segment != first.Segment || next.Block > first.Block+200 {
				t.Fatalf("manifests %+v and %+v; want one read to take in both", first, next)
			}
		} else {
			h.log.Hold()
			for i := range uint32(110) {
				h.submit(disklog.Hot, h.chunkWrite(i, 0, 1, uint64(i+1)))
			}
			h.submit(disklog.Hot, h.blob(disklog.BlobRaftEntries, 9, 100, 3))
			h.log.Release(&h.ctx, &h.out)
			h.absorb()
			h.run()
			rec = h.eventsOf(disklog.Durable)[0]
		}
		block := rec.LBA + core.LBA(h.record(rec).Layout.Blocks()) - 1
		h.put(disklog.Hot, h.chunkWrite(201, 0, 1, 2))
		durable := h.log.DurableLSN()
		h.crashLanding()
		fails := 0
		h.failWhen = func(a core.Action) core.DiskError {
			if a.Kind == core.ActDiskRead && a.LBA <= block && block < a.LBA+core.LBA(a.Len/core.BlockSize) && fails < 2 {
				fails++
				return core.DiskIO
			}
			return core.DiskOK
		}
		startsLosing(t, h, 1, durable)
		if fails != 2 {
			t.Errorf("behind the manifest %v: the block failed %d reads, want 2", behindManifest, fails)
		}
	}
}

// Two runs lie side by side, and the owner reads the one in front first, so that read takes in the other. A block of the other fails twice in
// it and then reads well: the start opens, as the second run is read again.
func TestARunThatFailsInTheReadOfTheOneBeforeItLoads(t *testing.T) {
	h := slotHarness(t, 4096, 8, testConfig(0))
	h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
	if err := h.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 1}, {Owner: runOwner, ReplayLSN: 1}}); err != nil {
		t.Fatal(err)
	}
	run := func(owner uint32, body []byte) disklog.Event {
		h.events = nil
		buf := h.alloc(len(body))
		copy(h.pool.Bytes(buf), body)
		if _, err := h.log.CheckpointPiece(&h.ctx, owner, buf, uint64(len(body)), true, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		return h.eventsOf(disklog.Durable)[0]
	}
	second := disklog.BlobRef{Segment: 2, Block: 3, LSN: 3}
	front := run(indexOwner, appendRef([]byte{1}, second))
	behind := run(runOwner, []byte{2})
	if behind.Segment != second.Segment || behind.Block != second.Block || behind.LSN != second.LSN || front.Segment != behind.Segment {
		t.Fatalf("runs at %+v and %+v; want the second at %+v", front, behind, second)
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		t.Fatal(err)
	}
	h.absorb()
	h.run()
	h.nameManifest()
	h.crashLanding()
	block, fails := behind.LBA+1, 0
	h.failWhen = func(a core.Action) core.DiskError {
		if a.Kind == core.ActDiskRead && a.LBA <= block && block < a.LBA+core.LBA(a.Len/core.BlockSize) && fails < 2 {
			fails++
			return core.DiskIO
		}
		return core.DiskOK
	}
	if res := h.recover(disklog.ModeOpen); res.err != nil || res.pieces != 2 || fails != 2 {
		t.Fatalf("%v, %d runs read, %d reads failed; want both runs after two", res, res.pieces, fails)
	}
}

// A block behind the manifest's record, in the same read, is bad, and holds nothing the manifest needs: the disk opens. One of the
// manifest itself fails the start, which names it. Where the manifest rotted instead, the start says so, and does not blame the block.
func TestABadBlockBehindTheManifestOpens(t *testing.T) {
	for _, c := range []struct {
		name string
		bad  core.LBA // from the manifest's header
		rots bool
	}{{"behind", 40, false}, {"the header", 0, false}, {"the data", 1, false}, {"behind, the manifest rotted", 40, true}} {
		t.Run(c.name, func(t *testing.T) {
			h := slotHarness(t, 4096, 8, testConfig(0))
			h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
			checkpointAt(t, h, 1)
			durable := h.log.DurableLSN()
			pos := h.log.Manifest()
			at := h.geo.LBA(pos.Segment, pos.Block)
			h.crashLanding()
			h.disk.StickyBad(at+c.bad, at+c.bad, sim.FailIO)
			if c.rots {
				h.disk.FlipBit(at+1, 7, 1)
			}
			for start := 1; start <= 3; start++ {
				res := h.recover(disklog.ModeOpen)
				var unread *disklog.UnreadError
				var corrupt *disklog.CorruptError
				switch {
				case c.rots:
					if !errors.As(res.err, &corrupt) || corrupt.LSN != pos.LSN {
						t.Fatalf("start %d: %v; want the manifest, LSN %d, corrupt", start, res.err, pos.LSN)
					}
				case c.bad < 2:
					if !errors.As(res.err, &unread) || unread.LBA != at+c.bad {
						t.Fatalf("start %d: %v; want block %d named", start, res.err, at+c.bad)
					}
				case res.err != nil || res.durable != durable || len(res.lostRecords) > 0:
					t.Fatalf("start %d: %v; want LSN %d", start, res, durable)
				}
				h.crashLanding()
			}
		})
	}
}

// Small runs lie side by side in one read, and a free block behind them all fails its reads. Each failed read of a real drive may take seconds,
// so 40 runs cost no more of them than one does.
func TestABadBlockBehindManyRunsIsNotReadAgainForEach(t *testing.T) {
	failed := map[int]int{}
	for _, runs := range []int{1, 40} {
		h := slotHarness(t, 4096, 8, testConfig(0))
		h.put(disklog.Hot, h.chunkWrite(1, 0, 1, 1))
		ix := []disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: 1}}
		for i := 1; i < runs; i++ {
			ix = append(ix, disklog.CheckpointIndex{Owner: uint32(100 + i), ReplayLSN: 1})
		}
		if err := h.log.BeginCheckpoint(ix); err != nil {
			t.Fatal(err)
		}
		var last disklog.Event
		for i := range runs {
			h.events = nil
			body := []byte{2}
			if i+1 < runs {
				body = appendRef([]byte{1}, disklog.BlobRef{Segment: 2, Block: uint32(3 + 2*i), LSN: uint64(3 + i)})
			}
			buf := h.alloc(len(body))
			copy(h.pool.Bytes(buf), body)
			if _, err := h.log.CheckpointPiece(&h.ctx, ix[i].Owner, buf, uint64(len(body)), true, &h.out); err != nil {
				t.Fatal(err)
			}
			h.absorb()
			h.run()
			last = h.eventsOf(disklog.Durable)[0]
		}
		if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
			t.Fatal(err)
		}
		h.absorb()
		h.run()
		h.nameManifest()
		h.crashLanding()
		fails := h.failTimes(h.geo.LBA(last.Segment, 200), -1)
		if res := h.recover(disklog.ModeOpen); res.err != nil || res.pieces != runs || *fails == 0 {
			t.Fatalf("%d runs: %v, %d read, %d reads failed", runs, res, res.pieces, *fails)
		}
		failed[runs] = *fails
	}
	if failed[40] > failed[1] {
		t.Errorf("%d reads failed behind 40 runs, %d behind one", failed[40], failed[1])
	}
}
