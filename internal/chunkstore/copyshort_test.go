package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A store counts as full once recovery copies kept failing for room for copyShortAfter, those that
// failed partway, after some of their records were durable, among them, unless one as large landed
// or none failed for copyShortGap between.
func TestAStoreWhoseCopiesKeepFailingForRoomIsFull(t *testing.T) {
	t.Parallel()
	type copyRun struct {
		at     core.Tick
		blocks uint16
		lands  bool
	}
	for _, tc := range []struct {
		name string
		runs []copyRun
		full bool
	}{
		{"kept failing", []copyRun{{0, 100, false}, {5 * sec, 60, false}, {9 * sec, 100, false}}, true},
		{"too short a run", []copyRun{{0, 100, false}, {5 * sec, 100, false}}, false},
		{"one as large landed", []copyRun{{0, 100, false}, {5 * sec, 100, true}, {9 * sec, 100, false}}, false},
		{"a smaller one landed", []copyRun{{0, 100, false}, {5 * sec, 10, true}, {9 * sec, 100, false}}, true},
		{"far apart", []copyRun{{0, 100, false}, {13 * sec, 100, false}, {26 * sec, 100, false}}, false},
	} {
		c := newRCluster(t, rtable(4, 2))
		start := c.s.Time()
		c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
			s, ch := r.Store(), chunkIn(pg0, 4, 0)
			var out Output
			for _, x := range tc.runs {
				oi := s.newOp(opWrite, Request{Pool: testPool, Chunk: ch, Recover: true})
				o := &s.ops[oi]
				o.chunk = s.chunkSlot(testPool, ch)
				entry := disklog.WriteEntry(testPool, ch, 1, 0, x.blocks)
				o.items = append(o.items, item{entry: entry, state: itemDurable}, item{entry: disklog.RecoveredEntry(testPool, ch, 1, 1)})
				if o.left = 1; x.lands {
					s.itemDone(oi, &out)
					continue
				}
				s.cl.refusedAt = start + x.at
				s.itemFailed(ctx, oi, 1, disklog.ErrNoSpace, &out)
			}
			if s.Full() != tc.full {
				t.Errorf("%s: full %v, want %v", tc.name, s.Full(), tc.full)
			}
		})
	}
}

// A store that counts as full for want of room for a copy says so until its free segments hold it, or, as a
// down disk is sent no delete that could make room, for a while: 5 minutes at first, twice as long each time
// it is short of room again, up to an hour, and 5 minutes again after a copy as large landed, not a smaller one
// nor one of no block refused.
func TestAStoreFullForACopyEndsOnceItsFreeSegmentsHoldItOrAfterAWhile(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
		s, now := r.Store(), ctx.Now
		refused := func(blocks int) {
			for range 3 {
				s.cl.refusedAt = now
				s.copyRefused(blocks)
				now += copyShortAfter / 2
			}
			now = s.cl.refusedAt
			if !s.Full() {
				t.Fatalf("copies of %d blocks refused for %d s and the store is not full", blocks, copyShortAfter/sec)
			}
		}
		if refused(core.BlocksPerChunk); s.log.CopyCost(core.BlocksPerChunk) > s.log.WriteRoom() {
			t.Fatal("the log has no room for a chunk")
		}
		if s.checkCopyRoom(now); s.Full() {
			t.Error("full with room for the copy it refused")
		}
		room := int(s.log.WriteRoom())
		for i, minutes := range []core.Tick{5, 10, 20, 40, 60, 60, 5} {
			if i == 6 {
				var landed op
				for n := 0; n < room; n += core.BlocksPerChunk {
					landed.items = append(landed.items, item{entry: disklog.WriteEntry(testPool, chunkIn(pg0, 4, 0), 1, 0, core.BlocksPerChunk)})
				}
				s.copyEnded(&landed)
			}
			for range 3 {
				s.cl.refusedAt = now
				s.copyRefused(0)
				if now += copyShortAfter / 2; s.Full() {
					t.Fatalf("time %d: full for want of room for a copy of no block", i)
				}
				s.checkCopyRoom(now)
			}
			refused(room)
			now += minutes*60*sec - 1
			if s.checkCopyRoom(now); !s.Full() {
				t.Errorf("time %d: not full %d minutes after the last refusal", i, minutes)
			}
			now++
			if s.checkCopyRoom(now); s.Full() {
				t.Errorf("time %d: still full %d minutes after the last refusal", i, minutes)
			}
			s.copyEnded(&op{items: []item{{entry: disklog.WriteEntry(testPool, chunkIn(pg0, 4, 0), 1, 0, 1)}}})
		}
	})
}
