package meta

import (
	"errors"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// The first leader commits its release as the format level and no later leader changes it;
// finalize raises it to the release asking only within the leader's own release. Each of the
// format model's planted rules breaks its part.
func TestPlantedFormatBugsBreakTheLevel(t *testing.T) {
	for _, plant := range []string{"", "bootEveryLeader", "finalizeAboveOwn"} {
		t.Run(plant, func(t *testing.T) {
			broke := false
			r, in := poolRun(t)
			heard := func(release uint32) {
				for n := range uint32(5) {
					r.heartbeat(&NodeReport{Node: n, Meta: true, Release: release})
				}
			}
			heard(3)
			in.Release = 3
			r.settle(in)
			if r.ctl.Format() != 3 {
				t.Fatalf("the first leader committed level %d", r.ctl.Format())
			}
			r.ctl = r.load(r.l)
			r.ctl.plant.bootEveryLeader = plant == "bootEveryLeader"
			heard(5)
			in.Release = 4
			r.settle(in)
			broke = broke || r.ctl.Format() != 3

			r.ctl.plant.finalizeAboveOwn = plant == "finalizeAboveOwn"
			err := r.ctl.Finalize(5, 4)
			broke = broke || !errors.Is(err, ErrFormatLevel)

			if broke != (plant != "") {
				t.Fatalf("plant %q: broke %v (format %d, finalize %v)", plant, broke, r.ctl.Format(), err)
			}
		})
	}
}

// Finalize through the leader is answered once the level commits, refused for a level above the
// leader's release, and taken at once for one the committed level holds, as a resend of one that
// committed is.
func TestFinalizeRaisesTheLevelToTheReleaseAsking(t *testing.T) {
	r := newHostRun(t)
	r.hs[0].release = 2
	r.lead()
	r.run(StepInterval * 3)
	r.answers()
	r.admin(1, Admin{Op: AdminFinalize, Level: 3})
	r.admin(2, Admin{Op: AdminFinalize, Level: 2})
	r.run(StepInterval * 3)
	r.hs[0].release = 3
	r.run(reportInterval)
	r.admin(3, Admin{Op: AdminFinalize, Level: 3})
	r.run(StepInterval * 5)
	got := r.answers()
	if len(got[1]) != 1 || !strings.Contains(got[1][0].Refused, ErrFormatLevel.Error()) {
		t.Fatalf("finalize 1 answered %+v", got[1])
	}
	if len(got[2]) != 1 || got[2][0].Refused != "" {
		t.Fatalf("finalize to the committed level answered %+v", got[2])
	}
	if len(got[3]) != 1 || got[3][0].Refused != "" || r.hs[0].Control().Format() != 3 {
		t.Fatalf("finalize to 3 answered %+v, level %d", got[3], r.hs[0].Control().Format())
	}
}

// Finalize is refused while a voter of the control-plane group runs a release below the level
// asked: committing it would stop that voter, and two such voters of three stop the group.
func TestFinalizeWaitsForEveryVoter(t *testing.T) {
	for _, plant := range []string{"", "finalizeSkipsVoters"} {
		t.Run(plant, func(t *testing.T) {
			r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
			for _, h := range r.hs {
				h.release = 1
			}
			l := r.leader()
			r.run(reportInterval * 2)
			c := r.hs[l].Control()
			if c == nil || c.Format() != 1 {
				t.Fatalf("the first leader committed no level 1")
			}
			c.plant.finalizeSkipsVoters = plant != ""
			r.hs[l].release = 2
			r.run(reportInterval)
			stopped := 0
			if err := c.Finalize(2, 2); !errors.Is(err, ErrFormatLevel) {
				r.failing = true
				r.run(reportInterval * 3)
				for _, h := range r.hs {
					if errors.Is(h.Err(), ErrOldRelease) {
						stopped++
					}
				}
			}
			if broke := stopped != 0; broke != (plant != "") {
				t.Fatalf("finalize to 2 with two voters on release 1: %d voters stopped", stopped)
			}
		})
	}
}

// A control-plane voter restarted on a release below the committed format level stops for good
// at its once-a-second check, and the group goes on under the others.
func TestAVoterRestartedBelowTheFormatLevelStops(t *testing.T) {
	for _, plant := range []string{"", "oldLeads"} {
		t.Run(plant, func(t *testing.T) {
			r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
			for _, h := range r.hs {
				h.release = 2
			}
			l := r.leader()
			r.run(reportInterval * 2)
			if c := r.hs[l].Control(); c == nil || c.Format() != 2 {
				t.Fatalf("the first leader committed no level 2: %v", c)
			}
			r.plant = func(h *CtlHost) { h.plant.oldLeads = plant != "" }
			old := (l + 1) % 3
			cfg := r.config(old)
			cfg.Release = 1
			r.restartWith(old, cfg)
			r.failing = true
			r.run(reportInterval * 3)
			if stopped := errors.Is(r.hs[old].Err(), ErrOldRelease); stopped == (plant != "") {
				t.Fatalf("voter %d on release 1 under level 2: err %v", old, r.hs[old].Err())
			}
			if l := r.leader(); plant == "" && (l == old || r.hs[l].Err() != nil) {
				t.Fatalf("voter %d leads after stopping", l)
			}
		})
	}
}

// A control-plane voter that applied a format level above its release and wins an election before
// its once-a-second check stops before it leads.
func TestAVoterBelowTheFormatLevelNeverLeads(t *testing.T) {
	for _, plant := range []string{"", "oldLeads"} {
		t.Run(plant, func(t *testing.T) {
			r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
			for _, h := range r.hs {
				h.release = 2
				h.plant.oldLeads = plant != ""
			}
			l := r.leader()
			r.run(reportInterval * 2)
			if c := r.hs[l].Control(); c == nil || c.Format() != 2 {
				t.Fatalf("the first leader committed no level 2: %v", c)
			}
			old, idle := (l+1)%3, (l+2)%3
			r.hs[old].release, r.hs[old].reportAt = 1, 1<<62
			r.down[l], r.paused[idle] = true, true
			r.failing = true
			for range 2000 {
				if r.run(raftshard.TickInterval); r.hs[old].Err() != nil || r.hs[old].Control() != nil {
					break
				}
			}
			if stopped := errors.Is(r.hs[old].Err(), ErrOldRelease) && r.hs[old].Control() == nil; stopped == (plant != "") {
				t.Fatalf("voter %d on release 1 under level 2: err %v, leads %v", old, r.hs[old].Err(), r.hs[old].Control() != nil)
			}
		})
	}
}

// A node whose last report ran a release below the format level stays in the leader's heard list
// past node_down_after, with that release, so status keeps saying why it stopped after the restarts
// give up; its next report, at any release, takes it out, and a node at the level, or one neither
// the disk record nor the session table names, is forgotten.
func TestANodeBelowTheFormatLevelOutlivesNodeDownAfter(t *testing.T) {
	r, in := poolRun(t)
	for n := range uint32(5) {
		r.heartbeat(&NodeReport{Node: n, Meta: true, Release: 2})
	}
	if err := r.ctl.SetFormat(2); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.heartbeat(&NodeReport{Node: 0, Meta: true, Release: 1})
	r.heartbeat(&NodeReport{Node: 9, Release: 1})
	delete(r.reports, 0)
	delete(r.reports, 9)
	r.run(chunkstore.NodeDownAfter+30*sec, 0)
	heard := func() map[uint32]uint32 {
		m := map[uint32]uint32{}
		r.ctl.EachHeard(func(node, release uint32, _ core.Tick) {
			if _, ok := m[node]; ok {
				t.Fatalf("node %d heard twice", node)
			}
			m[node] = release
		})
		return m
	}
	if h := heard(); h[0] != 1 {
		t.Fatalf("past node_down_after the leader lists %v, not node 0 on release 1", h)
	} else if _, ok := h[9]; ok {
		t.Fatalf("the leader lists node 9, which nothing names, past node_down_after: %v", h)
	}
	r.heartbeat(&NodeReport{Node: 0, Meta: true, Release: 2})
	delete(r.reports, 0)
	if h := heard(); h[0] != 2 {
		t.Fatalf("after its upgrade the leader lists %v", h)
	}
	r.run(chunkstore.NodeDownAfter+30*sec, 0)
	if _, ok := heard()[0]; ok {
		t.Fatal("a node at the format level outlived node_down_after")
	}
}
