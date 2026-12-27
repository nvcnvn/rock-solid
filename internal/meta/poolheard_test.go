package meta

import (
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

// newVoters is a group of three voters that renew their leases themselves, so that each hears the others and none is cut off.
func newVoters(t *testing.T) *hostRun {
	return newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.renewing = true })
}

// nextLead has the others of host l, which dies, go on event by event until one leads, and returns it as its first event as leader left it.
func (r *hostRun) nextLead(l int) int {
	r.t.Helper()
	r.down[l] = true
	for range 6000 {
		r.now += raftshard.TickInterval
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
	hear := func(l int) {
		for n := uint32(2); n <= 4; n++ {
			r.reportAt(l, drives(n, 1, 1))
		}
	}
	for i := range r.hs {
		hear(i)
		r.reportAt(i, drives(5, 0, 2))
	}
	for range chunkstore.NodeDownAfter/StepInterval + 2 {
		for i := range r.hs {
			hear(i)
		}
		r.run(StepInterval)
	}
	l = r.nextLead(l)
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
		r.run(chunkstore.NodeDownAfter)
		if no := r.newPool(0, 3); no != "" {
			t.Errorf("first event %d: node_down_after later: refused %q", first, no)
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
	for range 4 {
		hear(func(n uint32) *NodeReport { return drives(n, 1, 4) })
		r.run(StepInterval)
	}
	r.down[l] = true
	joined := func(n uint32) *NodeReport { return drives(n, 4, 4) }
	hear(joined)
	l = r.nextLead(l)
	if no := r.newPool(l, 1); !strings.Contains(no, ErrDrivesPending.Error()+": 3 drives of node 2 just opened, 3 drives of node 3 just opened, 3 drives of node 4 just opened; run") {
		t.Errorf("refused %q, %d PGs, where the nodes' 12 drives call for %d", no, r.pgCount(1), chunkstore.PGCountFor(12, 3))
	}
	hear(joined)
	if no := r.newPool(l, 2); no != "" || r.pgCount(2) != chunkstore.PGCountFor(12, 3) {
		t.Errorf("once the nodes told it: refused %q, %d PGs", no, r.pgCount(2))
	}
}
