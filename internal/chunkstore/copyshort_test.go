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

// A store that counts as full for want of room for a copy says so until its free segments hold it, and no longer.
func TestAStoreFullForACopyEndsOnceItsFreeSegmentsHoldIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.call(0, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
		s := r.Store()
		room := int(s.log.WriteRoom())
		for _, tc := range []struct {
			blocks int
			full   bool
		}{{room, true}, {core.BlocksPerChunk, false}} {
			s.copies = copyShort{since: 1, last: ctx.Now, blocks: tc.blocks, full: true}
			if got := r.diskState(ctx).Full; got != tc.full {
				t.Errorf("a copy of %d blocks refused, room for %d: full %v, want %v", tc.blocks, room, got, tc.full)
			}
		}
	})
}
