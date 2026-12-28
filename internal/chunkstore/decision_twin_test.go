package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// answer is what the disk tells peering of the PG.
func (h *harness) answer() string {
	h.t.Helper()
	peer, decided, err := h.s.PeerState(testPool, 0, 1, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return fmt.Sprintf("decision %d, lost %v, %+v", decided, h.s.LostPG(testPool, 0, 1), peer)
}

// Two disks log the same, and one loses a sector of its newest record, the PG's decision. After every restart it answers peering as the other does: with a
// write in doubt that the decision settled; past a lost record, with a chunk that the decision lists; and past the lost record of its own list's first chunk.
func TestADiskAnswersAsIfItsNewestDecisionNeverRotted(t *testing.T) {
	t.Parallel()
	for name, log := range map[string]func(h *harness, b core.ChunkID, v uint64){
		"a write in doubt": func(h *harness, b core.ChunkID, v uint64) {
			h.sync(h.numbered(b, 0, 1, v+1, 2))
			h.tearNewest(disklog.EntryWrite)
			restart(h)
			if len(h.s.doubt) == 0 {
				t.Error("the damaged write is in no doubt")
			}
			h.sync(h.persist(0, 1, 4, nil))
		},
		"a lost record": func(h *harness, b core.ChunkID, v uint64) {
			c := core.ChunkID{Volume: 1, Inode: 7, Index: 3}
			h.sync(h.numbered(c, 0, 1, v, 1))
			x, _ := h.s.Index().Lookup(testPool, b, 0)
			disklogtest.RotHeader(h.disk, x.Header, 60, 1)
			h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: c, Version: v + 1}}))
		},
		"a lost record just before it": func(h *harness, b core.ChunkID, v uint64) {
			next := core.ChunkID{Volume: 1, Inode: 7, Index: 3}
			h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: next, Version: v}, {Chunk: b, Version: v + 1}}))
			_, marker := newestRecord(h.disk, uint64(h.s.Log().Superblock().SegmentBlocks))
			if len(marker.Entries) != 2 {
				t.Errorf("the marker's record holds %+v, want the second chunk listed too", marker.Entries)
			}
			eachRecord(h.disk, 0, core.LBA(h.disk.Blocks()), uint64(h.s.Log().Superblock().SegmentBlocks), func(at core.LBA, r disklog.RecordHeader) {
				if r.Record.LSN == marker.Record.LSN-1 {
					disklogtest.RotHeader(h.disk, at, 60, 1)
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var disks [2]*harness
			for i := range disks {
				h, b, v := decisionStore(t)
				log(h, b, v)
				if i == 1 {
					h.tearNewest(disklog.EntryDecision)
				}
				disks[i] = h
			}
			for start := range 3 {
				for _, h := range disks {
					restart(h)
				}
				if sound, damaged := disks[0].answer(), disks[1].answer(); sound != damaged {
					t.Fatalf("start %d: the disk answers\n%s, with its record sound\n%s", start+1, damaged, sound)
				}
			}
		})
	}
}

// await steps the store until each request of ids is answered, whatever else it has to do.
func (h *harness) await(ids ...uint64) {
	h.t.Helper()
	for _, id := range ids {
		for _, ok := h.replies[id]; !ok; _, ok = h.replies[id] {
			if !h.step() {
				h.t.Fatalf("request %d is never answered", id)
			}
		}
	}
}

// A start takes a decision from its damaged record, and the PG's next decision and a write under it are the first the disk logs then. Checkpoints follow,
// and restarts at any time: the disk holds the write and names the next decision.
func TestADecisionTakenAgainComesBeforeWhatFollowedIt(t *testing.T) {
	t.Parallel()
	h, b, v := decisionStore(t)
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 1, 4, nil, []ChunkVersion{{Chunk: b, Version: v}}, &h.out)
	h.take()
	h.sync(id)
	h.tearNewest(disklog.EntryDecision)
	w := MakeVersion(5, 1)
	h.replaying = func() {
		h.replaying = nil
		for !h.s.Serving() {
			h.step()
		}
		h.await(h.persist(0, 1, 5, nil), h.numbered(b, 0, 1, w, 5))
		h.queue = nil
	}
	for range 8 {
		restart(h)
		h.wantDecided("with the next decision logged", 0, 1, 5, b, 0)
		if top := h.s.newestWhole(testPool, b); top != w || h.s.LostPG(testPool, 0, 1) {
			t.Fatalf("the disk holds %#x, lost %v; want %#x", top, h.s.LostPG(testPool, 0, 1), w)
		}
		if !h.s.checkpointing {
			h.s.beginCheckpoint(&h.ctx, true, &h.out)
		}
		h.take()
		for range 3 {
			h.step()
		}
		h.queue = nil
	}
}
