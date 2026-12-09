package chunkstore

import (
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The cleaner view agrees with the pass it describes: its candidates are the segments pickVictims
// scores, those it says the replay floor holds are those the store keeps for the floor, a running
// pass's victim reads as one, and each lane's open segment as open.
func TestTheCleanerViewAgreesWithThePass(t *testing.T) {
	h, _, victim := heldJob(t, cleanConfig())
	view := h.s.CleanerView(nil)
	h.s.pickVictims()
	var candidates, floor []uint32
	for _, v := range view {
		switch v.Why {
		case whyCandidate:
			candidates = append(candidates, v.Segment)
		case whyFloor:
			floor = append(floor, v.Segment)
		}
	}
	var scored []uint32
	for _, c := range h.s.cl.candidate {
		scored = append(scored, c.segment)
	}
	slices.Sort(scored)
	if !slices.Equal(candidates, scored) || !slices.Equal(floor, h.s.cl.floorSegs) {
		t.Fatalf("view candidates %v, floor %v; the pass scored %v, kept %v for the floor", candidates, floor, scored, h.s.cl.floorSegs)
	}
	why := func(seg uint32) string {
		if i := slices.IndexFunc(view, func(v SegmentView) bool { return v.Segment == seg }); i >= 0 {
			return view[i].Why
		}
		return "absent"
	}
	if w := why(victim); w != whyVictim {
		t.Fatalf("the pass's victim %d reads %q", victim, w)
	}
	for _, l := range h.s.log.Lanes(nil) {
		if l.Segment != 0 && why(l.Segment) != "open" {
			t.Fatalf("lane %s's open segment %d reads %q", l.Name, l.Segment, why(l.Segment))
		}
	}
	if len(candidates) == 0 && len(floor) == 0 {
		t.Fatal("the view shows neither a candidate nor a segment the floor holds")
	}
}

// A restart leaves the writes of a decided PG past the last checkpoint unmapped, held for the
// next decision, so the log's recount gives their segments none of their blocks: the view counts
// them live as the store did before it stopped, so that inspect on a stopped disk reads what facts read.
func TestTheCleanerViewCountsTheWritesReplayHolds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	h.inv.Off(invReads)
	z := chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(z, 0, fill(8*core.BlockSize, 0x5a), 2)
	h.settle()
	h.settleChunk(z, h.s.Newest(testPool, z))
	live := func() map[uint32]uint32 {
		m := map[uint32]uint32{}
		for _, v := range h.s.CleanerView(nil) {
			m[v.Segment] = v.Live
		}
		return m
	}
	before := live()
	h.inv.Off(invReplay)
	restart(h)
	if g := h.s.Gated(testPool, 1); g[0] != 1 {
		t.Fatalf("after the restart PG 0 holds %v gated writes, want 1", g)
	}
	if after := live(); !maps.Equal(after, before) {
		t.Fatalf("live blocks per segment %v after the restart, %v before", after, before)
	}
}
