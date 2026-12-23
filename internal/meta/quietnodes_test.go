package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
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

// Half of the storage nodes heard is not most of them: a voter beside one of two cannot tell a dead peer from a cut network,
// so it claims nothing (docs/design/failure-detection.md, "Rejected for that case").
func TestOneSilentNodeOfTwoIsNotClaimed(t *testing.T) {
	h := &CtlHost{}
	for at := core.Tick(100 * sec); at <= 104*sec; at += sec {
		h.hears(1, at, at)
		if at == 100*sec {
			h.hears(2, at, at)
		}
	}
	for _, q := range h.quietNodes(&core.Context{Now: 104 * sec, Raw: 104 * sec}) {
		if q.id == 2 {
			t.Fatalf("one of two nodes silent, the voter claims it silent since %+v", q.last)
		}
	}
}

// A voter notes a cut as the nodes' reports come in, not only as it leads: cut off for 6 s, it leads after eight of nine
// nodes are back, and does not claim the ninth.
func TestTheCutIsNotedAsReportsArrive(t *testing.T) {
	r := newHostRun(t)
	const nodes = 9
	hear := func(n int) {
		for id := range uint32(n) {
			r.report(&NodeReport{Node: 20 + id, Meta: true, Opened: []OpenedDisk{{Device: devOf(id), Log: logOf(id)}}})
		}
	}
	hear(nodes)
	r.now += 6 * sec
	hear(nodes - 1)
	if len(r.h.nodes) != nodes {
		t.Fatalf("the voter knows %d nodes, want %d", len(r.h.nodes), nodes)
	}
	q := r.h.quietNodes(&core.Context{Now: r.now, Raw: r.now})
	if slices.ContainsFunc(q, func(n quietNode) bool { return n.id == 20+nodes-1 }) {
		t.Fatal("the voter, cut off until now, claims the one node not back yet silent")
	}
}

// A node that speaks to the new leader is alive, though its disk's heartbeats still go to the old one: its disk gets the grace
// again, where one that stays silent is down node_down_after after its last report.
func TestANodeThatSpeaksToTheNewLeaderKeepsItsDiskUp(t *testing.T) {
	for _, speaks := range []bool{false, true} {
		r := newCtlRun(t)
		r.now, r.raw = 100*sec, 100*sec
		r.ctl = r.load(r.l)
		r.ctl.quiet = []quietNode{{4, lease.Time{Boot: r.now - 3*sec, Raw: r.raw - 3*sec}}}
		r.hearAllBut(4)
		if speaks {
			nr := r.reports[4]
			r.heartbeat(&nr)
		}
		for range 5 {
			r.tick(sec)
			r.hearAllBut(4)
			r.event(0, nil)
		}
		if m, _ := r.ctl.det.Mark(5); (m == chunkstore.MarkUp) != speaks {
			t.Errorf("node 4 spoke to the new leader %v: 5 s into the lease its disk is %v", speaks, m)
		}
	}
}

func (r *ctlRun) hearAllBut(skip uint32) {
	for n := range uint32(5) {
		if n != skip {
			nr := r.reports[n]
			r.heartbeat(&nr)
			r.beat(n, 0, false)
		}
	}
}

// A detector started again after a failed commit gives a live node a heartbeat to speak, though the leader stood still for
// longer than node_down_after since the first one; one that stays silent is down then, with no grace.
func TestADetectorStartedAgainGivesASilentNodeAHeartbeat(t *testing.T) {
	r := newCtlRun(t)
	r.now, r.raw = 100*sec, 100*sec
	r.ctl = r.load(r.l)
	r.ctl.quiet = []quietNode{{4, lease.Time{Boot: r.now - 3*sec, Raw: r.raw - 3*sec}}}
	r.event(0, nil)
	r.tick(6 * sec)
	r.ctl.det = nil
	r.hearAllBut(4)
	if m, _ := r.ctl.det.Mark(5); m != chunkstore.MarkUp {
		t.Errorf("as the leader runs again, before it took a report of node 4, its disk is %v", m)
	}
	r.tick(sec)
	r.hearAllBut(4)
	if m, _ := r.ctl.det.Mark(5); m == chunkstore.MarkUp {
		t.Error("a heartbeat later the disk of node 4, silent for 10 s, is still up")
	}
}

// The heartbeat a detector leaves as it starts is a floor alone: a node last heard 3 s before the lease waits its whole
// node_down_after on the boot clock, though the raw clock runs a fifth faster.
func TestASilentNodesDiskWaitsForTheBootClockToo(t *testing.T) {
	r := newCtlRun(t)
	r.now, r.raw = 100*sec, 100*sec
	r.ctl = r.load(r.l)
	r.ctl.quiet = []quietNode{{4, lease.Time{Boot: r.now - 3*sec, Raw: r.raw - 3*sec*6/5}}}
	r.hearAllBut(4)
	for m := chunkstore.MarkUp; m != chunkstore.MarkDown && r.now < 120*sec; m, _ = r.ctl.det.Mark(5) {
		r.tick(sec / 10)
		r.raw += sec / 50
		r.hearAllBut(4)
		r.event(0, nil)
	}
	if r.now != 102*sec {
		t.Errorf("the disk is down at %d, want 102 s", r.now)
	}
}
