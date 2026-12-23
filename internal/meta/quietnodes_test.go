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
		h := &CtlHost{}
		h.hears(7, now-c.boot, raw-c.raw)
		h.hears(8, now, raw)
		h.hears(9, now, raw)
		h.cut = 0
		var want []quietNode
		if c.want != nil {
			want = []quietNode{{7, *c.want}}
		}
		got := h.quietNodes(&core.Context{Now: now, Raw: raw, Stood: c.stood})
		got = slices.DeleteFunc(got, func(n quietNode) bool { return n.id != 7 })
		if !slices.Equal(got, want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
	}
}

// hears has the host note a report of storage node id at the given times.
func (h *CtlHost) hears(id uint32, boot, raw core.Tick) {
	i := slices.IndexFunc(h.nodes, func(n heardNode) bool { return n.at.Node == id })
	if i < 0 {
		i = len(h.nodes)
		h.nodes = append(h.nodes, heardNode{at: core.NodeID{Node: id}, loops: []diskLoop{{log: uint64(id), loop: 1}}})
	}
	h.nodes[i].heard, h.nodes[i].raw = boot, raw
	h.hearing(&core.Context{Now: boot, Raw: raw})
}

// A voter that heard less than most of the storage nodes was itself cut off: it knows of none that it fell silent, not when
// some are back either, and of each again once it heard that one after most were back. Clients don't count.
func TestAVoterThatWasCutOffClaimsNobodySilent(t *testing.T) {
	const nodes, now = 9, 100 * sec
	h := &CtlHost{}
	claims := func(at core.Tick) (ids []uint32) {
		for _, q := range h.quietNodes(&core.Context{Now: at, Raw: at}) {
			if q.last.Boot < at {
				ids = append(ids, q.id)
			}
		}
		return ids
	}
	for id := uint32(1); id <= nodes; id++ {
		h.hears(id, now, now)
	}
	for id := uint32(nodes + 1); id < 100; id++ {
		h.nodes = append(h.nodes, heardNode{at: core.NodeID{Node: id}, heard: now + 6*sec, raw: now + 6*sec})
	}
	if got := claims(now + 6*sec); len(got) != 0 {
		t.Errorf("cut off for 6 s, it claims nodes %v silent", got)
	}
	for id := uint32(1); id < nodes; id++ {
		h.hears(id, now+6*sec+core.Tick(id), now+6*sec+core.Tick(id))
		if got := claims(now + 6*sec + core.Tick(id)); slices.Contains(got, nodes) {
			t.Fatalf("with %d of %d nodes back, it claims node %d silent, which it did not hear since", id, nodes, nodes)
		}
	}
	for _, at := range []core.Tick{now + 7*sec, now + 8*sec, now + 9*sec, now + 10*sec} {
		for id := uint32(1); id <= nodes; id++ {
			if id != 3 || at == now+7*sec {
				h.hears(id, at, at)
			}
		}
	}
	if got := claims(now + 10*sec); !slices.Equal(got, []uint32{3}) {
		t.Errorf("node 3 fell silent alone, it claims %v", got)
	}
}
