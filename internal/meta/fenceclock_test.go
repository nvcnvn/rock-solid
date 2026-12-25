package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// fenceClock counts, for each fenced session still in the table, the leader's time in which it owed the session's
// removal: every node with a disk up held the fence, and the leader had its lease and did not stand still.
type fenceClock struct{ owed map[uint64]core.Tick }

// stalled starts every count over: the leader drops the acknowledgment rounds that its stall spans.
func (f *fenceClock) stalled() { f.owed = nil }

// late counts d more for session id and reports whether its removal is late: a heartbeat interval, and two of the run's steps.
func (f *fenceClock) late(id uint64, d core.Tick) bool {
	if f.owed == nil {
		f.owed = map[uint64]core.Tick{}
	}
	f.owed[id] += d
	return f.owed[id] > sec+sec/5
}

// A leader that stands still half a second after a fence, before any node acknowledged it, owes the removal a heartbeat
// interval after the stall's end. Seed 26788 of the session run found a count that went on across the stall (26315f55), and
// called such a session late.
func TestAStallAcrossTheAcknowledgmentRoundRestartsTheRunsCount(t *testing.T) {
	for _, stall := range []bool{false, true} {
		var f fenceClock
		if f.late(3, sec/2) {
			t.Fatal("late half a second after the fence")
		}
		if stall {
			f.stalled()
		}
		if late := f.late(3, sec); late == stall {
			t.Errorf("stalled %v: late a second later: %v", stall, late)
		}
	}
}
