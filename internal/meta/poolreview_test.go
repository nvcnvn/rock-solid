package meta

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// The voter that takes the lead heard no node while it followed, as one the nodes could not reach or one just started: it knows the
// 3 disks of the record, whose nodes it has not heard, and must not size a pool by them alone.
func TestAPoolIsNotSizedByALeaderThatHasNotHeardTheRecordsNodes(t *testing.T) {
	r := newHostGroup(t, 3)
	r.leasing = true
	l := r.leading()
	for range 4 {
		for n := uint32(2); n <= 4; n++ {
			var m core.Msg
			if err := EncodeNodeReport(r.pool, hostGroup, yetToOpen(n, 1, "", "", ""), &m); err != nil {
				t.Fatal(err)
			}
			r.recvAt(l, core.NodeID{Node: n, Loop: 1}, m)
		}
		r.run(StepInterval)
	}
	r.down[l] = true
	leads := func(h *CtlHost) bool { return h != r.hs[l] && h.Control() != nil }
	for range 60 {
		if slices.ContainsFunc(r.hs, leads) {
			break
		}
		r.run(StepInterval)
	}
	if l = slices.IndexFunc(r.hs, leads); l < 0 {
		t.Fatal("no other voter took the lead")
	}
	r.h = r.hs[l]
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1}); !ok || an.Refused == "" {
		t.Errorf("answered %v, refused %q, %d PGs, where the nodes' 12 drives call for %d", ok, an.Refused, r.pgCount(1), chunkstore.PGCountFor(12, 3))
	}
}

// The refusal reaches the operator however many nodes and drives wait.
func TestARefusalOfManyNodesIsAnswered(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	held := make([]string, 100)
	for i := range held {
		held[i] = fmt.Sprintf("/dev/disk/by-id/%0230d", i)
	}
	for n := uint32(2); n < 98; n++ {
		r.report(yetToOpen(n, 0, held...))
	}
	no := r.asked(1, Admin{Op: AdminPool, Pool: 1})
	if !strings.Contains(no, "9592 drives more held") {
		t.Errorf("answered %.300q", no)
	}
	t.Logf("refusal of %d bytes; one report %d bytes of %d", len(no), len(appendNodeReport(nil, yetToOpen(2, 0, held...))), core.MaxMsgData)
}

// A drive whose disk joined in the same instant counts.
func TestAPoolAskedForAsTheLastDriveJoinsCountsIt(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 4, 4))
	}
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1}); no != "" || r.pgCount(1) != chunkstore.PGCountFor(12, 3) {
		t.Errorf("refused %q, %d PGs", no, r.pgCount(1))
	}
}

// Nodes name their drives alike, by the path, so a disk of one node is no reason to leave out the new drive of another. Red with
// the node left out of Control.records, which every other test passes.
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

// A disk removed for good counts toward no size, so the drive in its place holds the pool back. Red with Gone left out of
// Control.records, which every other test passes.
func TestADriveInThePlaceOfALostDiskHoldsAPoolBack(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(drives(2, 2, 2))
	r.report(drives(3, 2, 2))
	r.run(StepInterval)
	disks := r.h.Control().rec.Disks()
	id := disks[slices.IndexFunc(disks, func(d chunkstore.RecordedDisk) bool { return d.Node == 3 && d.Device == 2 })].ID
	if err := r.h.Control().rec.Remove(id); err != nil {
		t.Fatal(err)
	}
	r.report(yetToOpen(3, 1, ""))
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(1)}}); !strings.Contains(no, "1 drive of node 3 still being read") {
		t.Errorf("answered %q, %d PGs", no, r.pgCount(1))
	}
}

// A voter that takes the lead knows the drives yet to open from the reports it heard as a follower. Red with the list kept by the
// leader alone, which every other test passes: TestANewLeaderKnowsTheDrivesThatStillFormat covers the count only.
func TestANewLeaderKnowsTheDrivesYetToOpen(t *testing.T) {
	r := newHostGroup(t, 3)
	r.leasing = true
	report := func() {
		for n := uint32(2); n <= 4; n++ {
			for i := range r.hs {
				if r.down[i] {
					continue
				}
				var m core.Msg
				if err := EncodeNodeReport(r.pool, hostGroup, yetToOpen(n, 1, ""), &m); err != nil {
					t.Fatal(err)
				}
				r.recvAt(i, core.NodeID{Node: n, Loop: 1}, m)
			}
		}
	}
	l := r.leading()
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
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1}); !ok || !strings.Contains(an.Refused, "1 drive of node 4 still being read") {
		t.Errorf("the new leader answered %v, %q", ok, an.Refused)
	}
}
