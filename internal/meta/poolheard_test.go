package meta

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// newPool asks host l for a pool of 3 copies with no pg_count and returns the refusal, "" once it is made.
func (r *hostRun) newPool(l int, request uint64) string {
	r.t.Helper()
	an, ok := r.command(l, request, Admin{Op: AdminPool, Pool: core.PoolID(request)})
	if !ok {
		r.t.Fatal("never answered")
	}
	return an.Refused
}

// eachSecond runs for d, the nodes reporting each second by reports.
func (r *hostRun) eachSecond(d core.Tick, reports func()) {
	for end := r.now + d; r.now < end; {
		reports()
		r.run(min(1_000_000, end-r.now))
	}
}

// settled has the lone voter lead, and a node with no drives speak to it for so long that it waits for no other.
func (r *hostRun) settled() {
	r.t.Helper()
	r.lead()
	r.eachSecond(doubtFor+1_000_000, func() { r.report(&NodeReport{Node: 99}) })
}

// newVoters is a group of three voters that renew their leases themselves, so that each hears the others and none is cut off.
func newVoters(t *testing.T) *hostRun {
	return newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.renewing = true })
}

// nextLead has the others of host l, which dies, go on event by event until one leads, and returns it as its first event as leader left it.
// The nodes report each second meanwhile, by reports.
func (r *hostRun) nextLead(l int, reports ...func()) int {
	r.t.Helper()
	r.down[l] = true
	for i := range 6000 {
		r.now += raftshard.TickInterval
		if i%(1_000_000/int(raftshard.TickInterval)) == 0 {
			for _, report := range reports {
				report()
			}
		}
		for i := range r.hs {
			for _, timer := range []core.TimerID{1, StepTimer, chunkstore.LeaseTimer} {
				if r.down[i] {
					continue
				}
				r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
					r.onEvent(i, ctx, &core.Event{Kind: core.EvTimer, Timer: timer}, out)
				})
				r.drain()
				if r.hs[i].Control() != nil {
					r.h = r.hs[i]
					return i
				}
			}
		}
	}
	r.t.Fatal("no other voter took the lead")
	return 0
}

// A voter that followed for long after the nodes fell silent takes the lead. It heard them once, but what they said then tells nothing of
// the drives they come back with, so it waits for them from its first event on, as for nodes it never heard.
func TestANewLeaderWaitsForTheNodesLongSilent(t *testing.T) {
	r := newVoters(t)
	l := r.leading()
	for range 4 {
		for n := uint32(2); n <= 4; n++ {
			for i := range r.hs {
				r.reportAt(i, drives(n, 1, 1))
			}
		}
		r.run(StepInterval)
	}
	r.run(12 * chunkstore.NodeDownAfter)
	l = r.nextLead(l)
	if no := r.newPool(l, 1); !strings.Contains(no, "hear from node 2, node 3 and node 4") {
		t.Errorf("refused %q, %d PGs", no, r.pgCount(1))
	}
}

// What a node said of its drives before it fell silent for node_down_after no longer holds a pool back, also at a new leader's first event.
func TestANewLeaderHoldsNoPoolBackForTheDrivesOfANodeLongSilent(t *testing.T) {
	r := newVoters(t)
	l := r.leading()
	hear := func() {
		for i := range r.hs {
			for n := uint32(2); n <= 4 && !r.down[i]; n++ {
				r.reportAt(i, drives(n, 1, 1))
			}
		}
	}
	for i := range r.hs {
		r.reportAt(i, drives(5, 0, 2))
	}
	for range chunkstore.NodeDownAfter/StepInterval + 2 {
		hear()
		r.run(StepInterval)
	}
	l = r.nextLead(l, hear)
	if no := r.newPool(l, 1); no != "" {
		t.Errorf("refused %q", no)
	}
}

// The leader itself stood still for longer than node_down_after, as a paused machine or a stopped process does. It heard nothing, so its nodes
// were not silent, and it waits for them to speak again. A Resumed, a late step timer or the operator's command may be the first it takes.
func TestALeaderThatStoodStillWaitsForItsNodesToSpeakAgain(t *testing.T) {
	for _, first := range []core.EventKind{core.EvResumed, core.EvTimer, core.EvNetRecv} {
		r := newHostRun(t)
		r.lead()
		for n := uint32(2); n <= 4; n++ {
			r.report(yetToOpen(n, 1, "", "", ""))
		}
		r.run(StepInterval)
		if no := r.newPool(0, 1); !strings.Contains(no, "still being read") {
			t.Fatalf("before it stood still: %q", no)
		}
		r.now += 2 * chunkstore.NodeDownAfter
		if first != core.EvNetRecv {
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
				r.h.OnEvent(ctx, &core.Event{Kind: first, Timer: StepTimer}, out)
			})
			r.drain()
			r.run(StepInterval)
		}
		if no := r.newPool(0, 2); !strings.Contains(no, "hear from node 2, node 3 and node 4") {
			t.Errorf("first event %d: refused %q, %d PGs, where 12 drives call for %d", first, no, r.pgCount(2), chunkstore.PGCountFor(12, 3))
		}
		r.eachSecond(doubtFor, func() {
			for n := uint32(2); n <= 4; n++ {
				r.report(drives(n, 1, 1))
			}
		})
		if no := r.newPool(0, 3); no != "" {
			t.Errorf("first event %d: once each had the time to speak: refused %q", first, no)
		}
	}
}

// Drives whose format ended while no voter led are in no record yet: the nodes told the voters that they opened, which only a leader
// records. A new leader waits for the nodes to tell it, up to a second, and then sizes the pool by all 12 drives, but for one that it refuses.
func TestANewLeaderWaitsForTheDrivesThatOpenedWhileNoneLed(t *testing.T) {
	r := newVoters(t)
	l := r.leading()
	hear := func(says func(n uint32) *NodeReport) {
		for n := uint32(2); n <= 4; n++ {
			for i := range r.hs {
				if !r.down[i] {
					r.reportAt(i, says(n))
				}
			}
		}
	}
	for range heardWithin / StepInterval {
		hear(func(n uint32) *NodeReport { return drives(n, 1, 4) })
		r.run(StepInterval)
	}
	joined := func(n uint32) *NodeReport { return drives(n, 4, 4) }
	l = r.nextLead(l, func() { hear(joined) })
	if no := r.newPool(l, 1); !strings.Contains(no, ErrDrivesPending.Error()+": 3 drives of node 2 just opened, 3 drives of node 3 just opened, 3 drives of node 4 just opened; run") {
		t.Errorf("refused %q, %d PGs, where the nodes' 12 drives call for %d", no, r.pgCount(1), chunkstore.PGCountFor(12, 3))
	}
	hear(joined)
	if no := r.newPool(l, 2); no != "" || r.pgCount(2) != chunkstore.PGCountFor(12, 3) {
		t.Errorf("once the nodes told it: refused %q, %d PGs", no, r.pgCount(2))
	}
}

// Node 5 formats new drives and has no disk yet, so the record does not name it. The leader stood still, or started again, and the nodes with
// a disk report first: it makes no pool before node 5 had the time to report too, and then waits for its drives.
func TestALeaderNewToItsNodesWaitsForOneWithNoDiskYet(t *testing.T) {
	for _, loss := range []string{"stood still", "restarted", "restarted, a node's report its first event"} {
		r := newHostRun(t)
		r.lead()
		hear := func() {
			for n := uint32(2); n <= 4; n++ {
				r.report(drives(n, 1, 1))
			}
		}
		hear()
		r.report(drives(5, 0, 4))
		r.run(StepInterval)
		if loss != "stood still" {
			r.restart(0)
			if loss != "restarted" {
				hear()
			}
			r.lead()
		} else {
			r.now += 2 * chunkstore.NodeDownAfter
		}
		hear()
		if no := r.newPool(0, 1); !strings.Contains(no, ErrNodesUnheard.Error()+": the leader started or lost touch with the nodes and waits ") {
			t.Errorf("%s: refused %q, %d PGs, where the 7 drives call for %d", loss, no, r.pgCount(1), chunkstore.PGCountFor(7, 3))
		}
		r.report(drives(5, 0, 4))
		if no := r.newPool(0, 2); !strings.Contains(no, "4 drives of node 5 under format") {
			t.Errorf("%s: once node 5 reported: refused %q", loss, no)
		}
		r.eachSecond(doubtFor, func() {
			hear()
			r.report(drives(5, 4, 4))
		})
		if no := r.newPool(0, 3); no != "" || r.pgCount(3) != chunkstore.PGCountFor(7, 3) {
			t.Errorf("%s: once its drives joined: refused %q, %d PGs", loss, no, r.pgCount(3))
		}
	}
}

// A voter that heard the nodes while it followed makes a pool at its first event as leader: a change of leader costs a healthy cluster no wait.
func TestANewLeaderThatHeardTheNodesMakesAPoolAtOnce(t *testing.T) {
	r := newVoters(t)
	l := r.leading()
	hear := func() {
		for i := range r.hs {
			for n := uint32(2); n <= 4 && !r.down[i]; n++ {
				r.reportAt(i, drives(n, 1, 1))
			}
		}
	}
	for range 3 {
		hear()
		r.run(1_000_000)
	}
	l = r.nextLead(l, hear)
	if no := r.newPool(l, 1); no != "" || r.pgCount(1) != chunkstore.PGCountFor(3, 3) {
		t.Errorf("refused %q, %d PGs", no, r.pgCount(1))
	}
}

// A command but pool, as the first event after a standstill, is answered by what the nodes last said: none of them was silent.
func TestAfterAStandstillOtherCommandsKnowTheNodesYet(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 1))
	}
	r.report(drives(5, 0, 2))
	r.run(StepInterval)
	r.now += 2 * chunkstore.NodeDownAfter
	r.answers()
	r.admin(1, Admin{Op: AdminMembership})
	i := slices.IndexFunc(r.sent, func(a core.Action) bool { _, k, _, _ := Peek(&a.Msg); return a.Peer == operator && k == KindDisks })
	if i < 0 {
		t.Fatal("no membership came back")
	}
	var ms Membership
	if err := DecodeDisks(r.pool, &r.sent[i].Msg, &ms); err != nil || len(ms.Disks) != 3 {
		t.Errorf("the membership names %d disks, %v, want 3", len(ms.Disks), err)
	}
	if no := r.asked(2, Admin{Op: AdminHold, Node: 5, For: AgeStep}); !strings.Contains(no, "it has 2 drives under format") {
		t.Errorf("a hold of a node that formats: answered %q", no)
	}
}

// A drive whose log the record refuses, as a clone of another node's disk or another cluster's drive has, opened while no voter led. The new
// leader waits for it only until its node reports, though the record never takes it.
func TestADriveWhoseLogIsRefusedHoldsNoPoolBackPastItsNodesReport(t *testing.T) {
	r := newVoters(t)
	r.failing = true
	l := r.leading()
	hear := func() {
		for i := range r.hs {
			for n := uint32(2); n <= 4 && !r.down[i]; n++ {
				r.reportAt(i, drives(n, 1, 1))
			}
			if !r.down[i] {
				cloned := drives(5, 1, 1)
				cloned.Opened[0].Log = drives(2, 1, 1).Opened[0].Log
				cloned.Opened = append(cloned.Opened, OpenedDisk{Device: 1, Log: 0x9999, Blocks: 1 << 20})
				r.reportAt(i, cloned)
			}
		}
	}
	for range heardWithin/StepInterval + 1 {
		hear()
		r.run(StepInterval)
	}
	l = r.nextLead(l, hear)
	if no := r.newPool(l, 1); !strings.Contains(no, "1 drive of node 5 just opened") {
		t.Errorf("before node 5 reports: refused %q", no)
	}
	r.run(StepInterval)
	hear()
	if no := r.newPool(l, 2); no != "" {
		t.Errorf("once node 5 reported: refused %q", no)
	}
}

// No node reaches a voter for a while, though its loop runs on and the other voters speak with it; or a node of its own machine still does, and
// the others do not. Nodes 2 to 4 are back first, each at its own time, and node 5, which has four new drives, last, as its connection tried
// again last. No pool is made in between, however long the cut was; one is made once node 5's drives joined.
func TestAPoolWaitsForEveryLiveNodeAfterALossOfTheNodes(t *testing.T) {
	const second = core.Tick(1_000_000)
	for _, voters := range []int{1, 3} {
		for _, near := range []bool{false, true} {
			for _, disks := range []int{0, 1} {
				for _, cut := range []core.Tick{3 * second, 4_500_000, 5 * second, 6_900_000, 9 * second, 20 * second, 60 * second} {
					r := newHostGroupWith(t, voters, ctlLogConfig(), func(r *hostRun) { r.renewing = voters > 1 })
					l := 0
					if voters == 1 {
						r.lead()
					} else {
						l = r.leading()
					}
					r.h = r.hs[l]
					says := func(nr *NodeReport) {
						for i := range r.hs {
							r.reportAt(i, nr)
						}
					}
					local := func() {
						if near {
							says(drives(6, 1, 1))
						}
					}
					r.eachSecond(12*second, func() {
						local()
						for n := uint32(2); n <= 4; n++ {
							says(drives(n, 1, 1))
						}
						says(drives(5, disks, 4+disks))
					})
					r.eachSecond(cut-second, local)
					late, last := min(cut, MoveAfter)*9/10, core.Tick(0)
					for n := uint32(2); n <= 4; n++ {
						for back := r.now + late/4; r.now < back; {
							local()
							for m := uint32(2); m <= n; m++ {
								says(drives(m, 1, 1))
							}
							r.run(StepInterval)
							last++
							if no := r.newPool(l, uint64(last)); no == "" {
								t.Fatalf("%d voters, a node beside them %v, node 5 with %d disks, cut for %d ms: a pool of %d PGs was made without node 5's 4 new drives",
									voters, near, disks, cut/1000, r.pgCount(core.PoolID(last)))
							}
						}
					}
					r.eachSecond(doubtFor, func() {
						local()
						for n := uint32(2); n <= 4; n++ {
							says(drives(n, 1, 1))
						}
						says(drives(5, 4+disks, 4+disks))
					})
					if no := r.newPool(l, 1000); no != "" {
						t.Errorf("%d voters, a node beside them %v, node 5 with %d disks, cut for %d ms: with every node back: refused %q", voters, near, disks, cut/1000, no)
					}
				}
			}
		}
	}
}

// Nodes whose connections come and go for ever, or a leader that stands still over and over, hold no pool back for ever: one is made once the
// leader was in touch for DoubtMost in all, 17 s, and no node's flapping alone holds any back. A node must speak then: with none heard a pool waits.
func TestNoFlappingHoldsAPoolBackForEver(t *testing.T) {
	const second = core.Tick(1_000_000)
	all := func(uint32, core.Tick) bool { return true }
	never := func(core.Tick) core.Tick { return 0 }
	for _, c := range []struct {
		name  string
		up    func(n uint32, sec core.Tick) bool
		stall func(sec core.Tick) core.Tick
		most  core.Tick
	}{
		{"healthy", all, never, 0},
		{"every node 1 s in 3", func(_ uint32, s core.Tick) bool { return s%3 == 0 }, never, 40 * second},
		{"every node 1 s in 7", func(_ uint32, s core.Tick) bool { return s%7 == 0 }, never, 90 * second},
		{"one of three nodes 1 s in 7", func(n uint32, s core.Tick) bool { return n > 2 || s%7 == 0 }, never, 0},
		{"two of three nodes 1 s in 4", func(n uint32, s core.Tick) bool { return n > 3 || s%4 == 0 }, never, 60 * second},
		{"two of three nodes 1 s in 7", func(n uint32, s core.Tick) bool { return n > 3 || s%7 == 0 }, never, 60 * second},
		{"a leader that stalls 2.1 s in 4", all, func(s core.Tick) core.Tick {
			if s%4 == 0 {
				return 2_100_000
			}
			return 0
		}, 80 * second},
		{"a leader that stalls 2.1 s in 4, one of three nodes gone for good", func(n uint32, _ core.Tick) bool { return n < 4 }, func(s core.Tick) core.Tick {
			if s%4 == 0 {
				return 2_100_000
			}
			return 0
		}, 80 * second},
	} {
		r := newHostRun(t)
		r.lead()
		r.eachSecond(4*second, func() {
			for n := uint32(2); n <= 4; n++ {
				r.report(drives(n, 1, 1))
			}
		})
		start, last, longest := r.now, r.now, core.Tick(0)
		for r.now < start+150*second {
			sec := (r.now - start) / second
			for n := uint32(2); n <= 4; n++ {
				if c.up(n, sec) {
					r.report(drives(n, 1, 1))
				}
			}
			r.now += c.stall(sec)
			for range 2 {
				r.do(0, func(ctx *core.Context, _ *CtlHostOutput) {
					r.h.hearing(ctx)
					r.h.ctl.begin(ctx.Now)
					if r.h.sized(1, chunkstore.PoolSpec{}) == nil {
						last = r.now
					}
				})
				longest = max(longest, r.now-last)
				r.run(second/2 - r.now%StepInterval)
			}
		}
		if t.Logf("%s: at most %d ms with no pool", c.name, longest/1000); longest > c.most {
			t.Errorf("%s: no pool in %d ms, want one within %d", c.name, longest/1000, c.most/1000)
		}
	}

	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 1))
	}
	r.run(120 * second)
	if no := r.newPool(0, 1); !strings.Contains(no, "the leader hears no storage node, and those that run may have new drives; start the nodes or mend their network to the leader, then run the command again") {
		t.Errorf("with no node heard for 2 minutes: refused %q", no)
	}
	if an, ok := r.command(0, 2, Admin{Op: AdminPool, Pool: 2, Spec: chunkstore.PoolSpec{PGCount: new(uint32(64))}}); !ok || an.Refused != "" {
		t.Errorf("with a pg_count: answered %v, refused %q", ok, an.Refused)
	}
}

// Node 5, with four new drives, is first heard 6 s after a loss that no clock of the leader shows, as a VM moved to another host stands still with
// its clocks; or after a loss of 9 s that comes a quiet while after the leader's nodes came and went for so long that its whole wait was spent. The
// other nodes speak all along, and no pool is made before node 5 is heard.
func TestAPoolWaitsAfterALossTheClocksDoNotShowAndAfterAnEarlierTrouble(t *testing.T) {
	const second = core.Tick(1_000_000)
	for _, moved := range []bool{true, false} {
		r := newHostRun(t)
		r.settled()
		hear := func() {
			for n := uint32(2); n <= 4; n++ {
				r.report(drives(n, 1, 1))
			}
		}
		r.eachSecond(10*second, hear)
		if moved {
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) { r.h.OnEvent(ctx, &core.Event{Kind: core.EvResumed}, out) })
			r.drain()
		} else {
			for range 20 {
				hear()
				r.run(3 * second)
			}
			r.eachSecond(20*second, hear)
			r.run(9 * second)
		}
		for i := range uint64(6) {
			hear()
			if no := r.newPool(0, 1+i); no == "" {
				t.Fatalf("moved %v: a pool was made %d s after the loss, before node 5 was heard", moved, i)
			}
			r.run(second)
		}
		r.report(drives(5, 0, 4))
		if no := r.newPool(0, 100); !strings.Contains(no, "4 drives of node 5 under format") {
			t.Errorf("moved %v: once node 5 spoke: refused %q", moved, no)
		}
	}
}

// A second loss while the wait after the first runs: node 5 tried again in neither gap, so its connection has been dead since the first and
// is back as late as after one long loss. Nodes 2 to 4 are back at once. No pool is made before node 5 is heard.
func TestAPoolWaitsAfterTwoLossesInARow(t *testing.T) {
	const second = core.Tick(1_000_000)
	r := newHostRun(t)
	r.settled()
	hear := func() {
		for n := uint32(2); n <= 4; n++ {
			r.report(drives(n, 1, 1))
		}
	}
	r.eachSecond(20*second, func() { hear(); r.report(drives(5, 0, 4)) })
	r.run(3 * second)
	r.eachSecond(second, hear)
	r.run(3 * second)
	for i := range uint64(5) {
		hear()
		if no := r.newPool(0, 1+i); no == "" {
			t.Fatalf("a pool was made %d s after the second loss, before node 5, dead for 7 s then, was heard", i)
		}
		r.run(second)
	}
	hear()
	if no := r.newPool(0, 50); no == "" {
		t.Fatal("a pool was made 5 s after the second loss, before node 5, dead for 7 s then, was heard")
	}
}

// A second, shorter loss does not cut short the wait after a longer one: node 5 is back 6 s after the first, of 8 s, and is waited for.
func TestAShortLossCutsNoLongerWaitShort(t *testing.T) {
	const second = core.Tick(1_000_000)
	r := newHostRun(t)
	r.settled()
	hear := func() {
		for n := uint32(2); n <= 4; n++ {
			r.report(drives(n, 1, 1))
		}
	}
	r.eachSecond(20*second, func() { hear(); r.report(drives(5, 0, 4)) })
	r.run(8 * second)
	r.eachSecond(second, hear)
	r.run(2_100_000)
	for i := range uint64(5) {
		hear()
		if no := r.newPool(0, 1+i); no == "" {
			t.Fatalf("a pool was made %d s after a loss of 2 s that came 1 s after one of 8 s, before node 5 was heard", i)
		}
		r.run(second)
	}
}
