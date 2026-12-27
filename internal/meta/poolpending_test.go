package meta

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// reportAt hands host i node nr.Node's report.
func (r *hostRun) reportAt(i int, nr *NodeReport) {
	r.t.Helper()
	var m core.Msg
	if err := EncodeNodeReport(r.pool, hostGroup, nr, &m); err != nil {
		r.t.Fatal(err)
	}
	r.recvAt(i, core.NodeID{Node: nr.Node, Loop: 1}, m)
}

// failedOver is a group of three voters whose first leader died, and the voter that leads since. Nodes 2 to 4 sent the first leader
// what says says of each, and the other voters too, until one led, if all.
func failedOver(t *testing.T, says func(node uint32) *NodeReport, all bool) (*hostRun, int) {
	t.Helper()
	r := newVoters(t)
	l := r.leading()
	report := func() {
		for n := uint32(2); n <= 4; n++ {
			for i := range r.hs {
				if !r.down[i] && (all || i == l) {
					r.reportAt(i, says(n))
				}
			}
		}
	}
	for range 4 {
		report()
		r.run(StepInterval)
	}
	r.down[l] = true
	leads := func(h *CtlHost) bool { return h != r.hs[l] && h.Control() != nil }
	for range 60 {
		if slices.ContainsFunc(r.hs, leads) {
			break
		}
		report()
		r.run(StepInterval)
	}
	if l = slices.IndexFunc(r.hs, leads); l < 0 {
		t.Fatal("no other voter took the lead")
	}
	r.h = r.hs[l]
	return r, l
}

// A voter that takes the lead knows the drives yet to open from the reports it heard as a follower.
func TestANewLeaderKnowsTheDrivesYetToOpen(t *testing.T) {
	r, l := failedOver(t, func(n uint32) *NodeReport { return yetToOpen(n, 1, "") }, true)
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1}); !ok || !strings.Contains(an.Refused, "1 drive of node 4 still being read") {
		t.Errorf("the new leader answered %v, %q", ok, an.Refused)
	}
}

// A leader that has not heard from the nodes of the record's disks, as they could not reach it before it led, does not know their new drives:
// it sizes no pool until each has told it, or has been silent for node_down_after of its lead.
func TestANewLeaderSizesNoPoolBeforeTheRecordsNodesSpeak(t *testing.T) {
	says := func(n uint32) *NodeReport { return yetToOpen(n, 1, "", "", "") }
	for _, dead := range []bool{false, true} {
		r, l := failedOver(t, says, false)
		an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1})
		if !ok || !strings.Contains(an.Refused, ErrNodesUnheard.Error()+": the leader waits up to 5 s to hear from node 2, node 3 and node 4, which may have new drives; run the command again, or") {
			t.Fatalf("answered %v, refused %q, %d PGs, where the nodes' 12 drives call for %d", ok, an.Refused, r.pgCount(1), chunkstore.PGCountFor(12, 3))
		}
		if an, ok := r.command(l, 2, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{PGCount: new(uint32(64))}}); !ok || an.Refused != "" {
			t.Errorf("with a pg_count: answered %v, refused %q", ok, an.Refused)
		}
		if dead {
			r.reportAt(l, drives(2, 1, 1))
			r.reportAt(l, drives(3, 1, 1))
			if an, ok := r.command(l, 3, Admin{Op: AdminPool, Pool: 2}); !ok || !strings.Contains(an.Refused, "hear from node 4, which") {
				t.Errorf("with node 4 dead: answered %v, refused %q", ok, an.Refused)
			}
			r.eachSecond(doubtFor, func() {
				r.reportAt(l, drives(2, 1, 1))
				r.reportAt(l, drives(3, 1, 1))
			})
			if an, ok := r.command(l, 4, Admin{Op: AdminPool, Pool: 2}); !ok || an.Refused != "" {
				t.Errorf("with node 4 dead for as long as a live node may take: answered %v, refused %q", ok, an.Refused)
			}
			continue
		}
		for n := uint32(2); n <= 4; n++ {
			r.reportAt(l, says(n))
		}
		if an, ok := r.command(l, 3, Admin{Op: AdminPool, Pool: 2}); !ok || !strings.Contains(an.Refused, ErrDrivesPending.Error()+": 3 drives of node 2 still being read") {
			t.Errorf("once the nodes spoke: answered %v, refused %q", ok, an.Refused)
		}
		r.eachSecond(doubtFor, func() {
			for n := uint32(2); n <= 4; n++ {
				r.reportAt(l, drives(n, 4, 4))
			}
		})
		if an, ok := r.command(l, 4, Admin{Op: AdminPool, Pool: 2}); !ok || an.Refused != "" || r.pgCount(2) != chunkstore.PGCountFor(12, 3) {
			t.Errorf("once the drives joined: answered %v, refused %q, %d PGs", ok, an.Refused, r.pgCount(2))
		}
	}
}

// A node whose disks are all removed for good may never come back, so a new leader waits for none of its reports.
func TestANewLeaderDoesNotWaitForANodeOfLostDisks(t *testing.T) {
	r, l := failedOver(t, func(n uint32) *NodeReport { return drives(n, 1, 1) }, false)
	r.removeDisk(4, 1)
	r.eachSecond(doubtFor, func() {
		r.reportAt(l, drives(2, 1, 1))
		r.reportAt(l, drives(3, 1, 1))
	})
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(2)}}); !ok || an.Refused != "" {
		t.Errorf("answered %v, refused %q", ok, an.Refused)
	}
}

// removeDisk removes the disk of node's device from the leader's record for good.
func (r *hostRun) removeDisk(node uint32, device uint64) {
	r.t.Helper()
	rec := &r.h.Control().rec
	for _, d := range rec.Disks() {
		if d.Node == node && d.Device == device {
			if err := rec.Remove(d.ID); err != nil {
				r.t.Fatal(err)
			}
			return
		}
	}
	r.t.Fatalf("the record has no disk of node %d's device %d", node, device)
}

// Nodes name their drives by the path, so alike: a disk of one node at a path is no reason to leave out the new drive of another
// at the same one.
func TestANewDriveIsNotTakenForAnotherNodesDisk(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(drives(2, 2, 2))
	r.report(drives(3, 1, 1))
	r.report(yetToOpen(3, 1, ""))
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(1)}}); !strings.Contains(no, "1 drive of node 3 still being read") {
		t.Errorf("answered %q, %d PGs", no, r.pgCount(1))
	}
}

// A disk removed for good counts toward no size, so the new drive in its place holds the pool back.
func TestADriveInThePlaceOfALostDiskHoldsAPoolBack(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(drives(2, 2, 2))
	r.report(drives(3, 2, 2))
	r.run(StepInterval)
	r.removeDisk(3, 2)
	r.report(yetToOpen(3, 1, ""))
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(1)}}); !strings.Contains(no, "1 drive of node 3 still being read") {
		t.Errorf("answered %q, %d PGs", no, r.pgCount(1))
	}
}
