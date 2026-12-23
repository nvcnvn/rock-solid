package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// Half of the storage nodes heard is not most of them: a voter beside one of two cannot tell a dead peer from a cut network,
// so it claims nothing (docs/design/failure-detection.md, "Rejected for that case"). Fails with 2*near < all in hearing.
func TestReviewOneSilentNodeOfTwoIsNotClaimed(t *testing.T) {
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
// nodes are back, and does not claim the ninth. Fails without report's call of hearing.
func TestReviewTheCutIsNotedAsReportsArrive(t *testing.T) {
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
// again, where one that stays silent is down node_down_after after its last report. Fails without Heartbeat's call of spoke.
func TestReviewANodeThatSpeaksToTheNewLeaderKeepsItsDiskUp(t *testing.T) {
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
