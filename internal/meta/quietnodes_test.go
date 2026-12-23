package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// A new leader takes a node as silent from its last report only when that came within MoveAfter on both its clocks, and
// from the end of its own loop's stop, with a heartbeat left at least: a voter that was stopped or slewed knows nothing.
func TestANewLeaderCountsANodesSilenceOnBothClocksAndNotItsOwnStop(t *testing.T) {
	const now, raw = 100 * sec, 80 * sec
	for _, c := range []struct {
		name             string
		boot, raw, stood core.Tick
		want             *lease.Time
	}{
		{"died with the old leader", 4 * sec, 4 * sec, 0, &lease.Time{Boot: now - 4*sec, Raw: raw - 4*sec}},
		{"boot clock slewed fast", 4 * sec, 3 * sec, 0, &lease.Time{Boot: now - 4*sec, Raw: raw - 3*sec}},
		{"silent for longer", 6 * sec, 6 * sec, 0, &lease.Time{Boot: now - 4*sec, Raw: raw - 4*sec}},
		{"silent past a failover", 8 * sec, 8 * sec, 0, nil},
		{"silent past a failover on the raw clock alone", 7 * sec, 8 * sec, 0, nil},
		{"a suspend, which only the boot clock counts", 60 * sec, sec, now, nil},
		{"the voter stopped until now", 6 * sec, 6 * sec, now, &lease.Time{Boot: now, Raw: raw}},
	} {
		h := &CtlHost{nodes: []heardNode{{at: core.NodeID{Node: 7}, heard: now - c.boot, raw: raw - c.raw}}}
		var want []quietNode
		if c.want != nil {
			want = []quietNode{{7, *c.want}}
		}
		if got := h.quietNodes(&core.Context{Now: now, Raw: raw, Stood: c.stood}); !slices.Equal(got, want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
	}
}
