package chunkstore

import (
	"slices"
	"testing"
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
