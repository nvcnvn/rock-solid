package meta

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// drives is node's report of drives of its own, the first ready of them opened and the others under format.
func drives(node uint32, ready, of int) *NodeReport {
	nr := &NodeReport{Node: node, Formatting: uint32(of - ready)}
	for d := range uint64(ready) {
		nr.Opened = append(nr.Opened, OpenedDisk{Device: d + 1, Log: uint64(node)<<8 | d, Blocks: 1 << 20})
	}
	return nr
}

// asked sends the host an operator's command and returns the refusal it was answered with, "" once it took effect.
func (r *hostRun) asked(request uint64, a Admin) string {
	r.t.Helper()
	r.answers()
	r.admin(request, a)
	for range 10 {
		if got := r.answers()[request]; len(got) == 1 {
			return got[0].Refused
		}
		r.run(StepInterval)
	}
	r.t.Fatalf("%+v was never answered", a)
	return ""
}

func (r *hostRun) pgCount(pool core.PoolID) uint32 {
	for _, p := range r.h.Control().Pools() {
		if p.ID == pool {
			return p.Pool.PGCount
		}
	}
	return 0
}

// Three nodes of 4 new drives have one ready each as the operator makes the pool. With no pg_count the command is refused,
// naming each node, its drives under format and both ways on, and once they are ready the pool gets the PGs that 12
// disks call for, not 3's.
func TestAPoolIsNotSizedWhileDrivesStillFormat(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 4))
	}
	r.run(StepInterval)
	no := r.asked(1, Admin{Op: AdminPool, Pool: 1})
	for _, want := range []string{ErrDrivesFormat.Error(), "3 drives of node 2, 3 drives of node 3, 3 drives of node 4", "again", "-pg-count"} {
		if !strings.Contains(no, want) {
			t.Errorf("answered %q, which lacks %q", no, want)
		}
	}
	r.report(drives(2, 4, 4))
	r.report(drives(3, 4, 4))
	r.report(drives(4, 3, 4))
	if no := r.asked(2, Admin{Op: AdminPool, Pool: 1}); !strings.Contains(no, ": 1 drive of node 4;") {
		t.Errorf("with one drive left to format: answered %q", no)
	}
	r.report(drives(4, 4, 4))
	if no := r.asked(3, Admin{Op: AdminPool, Pool: 1}); no != "" {
		t.Fatalf("with every drive ready: refused: %s", no)
	}
	if got, want := r.pgCount(1), chunkstore.PGCountFor(12, 3); got != want {
		t.Errorf("the pool has %d PGs, want %d for 12 disks", got, want)
	}
}

// What a drive under format does not hold back: a pool given its pg_count, a change of a pool that exists or the same
// command again, and any pool once its node fell silent. A setting no pool takes is refused for itself.
func TestADriveUnderFormatHoldsBackOnlyAPoolSizedByIt(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	hear := func(last uint32) {
		for n := uint32(2); n <= last; n++ {
			r.report(drives(n, 1, 1))
		}
	}
	hear(4)
	r.report(drives(5, 0, 2))
	r.run(StepInterval)
	if no := r.asked(1, Admin{Op: AdminPool, Pool: 1, Spec: chunkstore.PoolSpec{Replicas: new(9)}}); no == "" || strings.Contains(no, ErrDrivesFormat.Error()) {
		t.Errorf("9 replicas: answered %q", no)
	}
	for i, spec := range []chunkstore.PoolSpec{{PGCount: new(uint32(64))}, {}, {WriteLimit: new(uint8(50))}} {
		if no := r.asked(uint64(i)+2, Admin{Op: AdminPool, Pool: 1, Spec: spec}); no != "" || r.pgCount(1) != 64 {
			t.Errorf("command %d on pool 1: refused %q, %d PGs", i, no, r.pgCount(1))
		}
	}
	if no := r.asked(5, Admin{Op: AdminPool, Pool: 2}); !strings.Contains(no, "2 drives of node 5") {
		t.Errorf("a second pool with no pg_count: answered %q", no)
	}
	for range chunkstore.NodeDownAfter/StepInterval + 2 {
		hear(4)
		r.run(StepInterval)
	}
	if no := r.asked(6, Admin{Op: AdminPool, Pool: 2}); no != "" {
		t.Errorf("with the node of the drives under format silent for node_down_after: refused: %s", no)
	}
}

// A voter that takes the lead knows the drives under format from the reports it heard as a follower, before any node reports
// to it again.
func TestANewLeaderKnowsTheDrivesThatStillFormat(t *testing.T) {
	r := newHostGroup(t, 3)
	r.leasing = true
	report := func() {
		for n := uint32(2); n <= 4; n++ {
			for i := range r.hs {
				if r.down[i] {
					continue
				}
				var m core.Msg
				if err := EncodeNodeReport(r.pool, hostGroup, drives(n, 1, 4), &m); err != nil {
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
	if an, ok := r.command(l, 1, Admin{Op: AdminPool, Pool: 1}); !ok || !strings.Contains(an.Refused, "3 drives of node 2, 3 drives of node 3, 3 drives of node 4") {
		t.Errorf("the new leader answered %v, %q", ok, an.Refused)
	}
}

// An operator's command on a node whose drives all still format says so, rather than only that the node has no disk.
func TestANodeActionSaysThatTheNodesDrivesStillFormat(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(drives(2, 0, 4))
	r.run(StepInterval)
	for i, a := range []Admin{{Op: AdminMaintenance, Node: 2, For: AgeStep}, {Op: AdminHold, Node: 2, For: AgeStep}, {Op: AdminRefill, Node: 2}} {
		for _, a.DryRun = range []bool{true, false} {
			if no := r.asked(uint64(2*i+map[bool]int{true: 1, false: 2}[a.DryRun]), a); !strings.Contains(no, "node 2: "+ErrUnknownNode.Error()) || !strings.Contains(no, "yet: it has 4 drives under format") {
				t.Errorf("%+v answered %q", a, no)
			}
		}
	}
	if no := r.asked(9, Admin{Op: AdminHold, Node: 3, For: AgeStep}); !strings.HasSuffix(no, ErrUnknownNode.Error()) {
		t.Errorf("a node never heard from: answered %q", no)
	}
}

// A report of a build from before the count of drives under format ends without it, and says none.
func TestAReportOfABuildBeforeTheFormattingCountSaysNone(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	full := appendNodeReport(nil, drives(2, 1, 1))
	for _, c := range []struct {
		body []byte
		want uint32
	}{{full[:len(full)-1], 0}, {full, 0}, {appendNodeReport(nil, drives(2, 1, 4)), 3}, {append(slices.Clone(full[:len(full)-1]), 0xff, 0xff, 0xff, 0xff, 0x1f), 0}} {
		var m core.Msg
		if err := encodeBody(pool, 1, KindNodeReport, 0, c.body, &m); err != nil {
			t.Fatal(err)
		}
		nr := NodeReport{Formatting: 7}
		err := DecodeNodeReport(pool, &m, &nr)
		if past := len(c.body) == len(full)+4; past != (err != nil) || !past && (nr.Formatting != c.want || len(nr.Opened) != 1) {
			t.Errorf("%x decodes to %+v, %v, want %d drives under format", c.body, nr, err, c.want)
		}
	}
}
