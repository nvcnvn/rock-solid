package meta

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// newPool asks host l for a pool of 3 copies with no pg_count.
func (r *hostRun) newPool(l int, request uint64) string {
	r.t.Helper()
	an, ok := r.command(l, request, Admin{Op: AdminPool, Pool: core.PoolID(request)})
	if !ok {
		r.t.Fatal("never answered")
	}
	return an.Refused
}

// A voter that followed for long after the nodes fell silent takes the lead: at its first event it still remembers them as heard,
// so it waits for no node though each may come back with new drives.
func TestReviewANewLeaderForgetsNodesLongSilent(t *testing.T) {
	r := newHostGroup(t, 3)
	r.leasing = true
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
	r.down[l] = true
	next := -1
	for range 6000 {
		r.now += 10_000
		if r.now%(300_000) == 0 {
			r.renewLeases()
		}
		for i := range r.hs {
			for _, timer := range []core.TimerID{1, StepTimer} {
				if r.down[i] {
					continue
				}
				r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
					r.onEvent(i, ctx, &core.Event{Kind: core.EvTimer, Timer: timer}, out)
				})
				r.drain()
				if next < 0 && r.hs[i].Control() != nil {
					next = i
				}
			}
			if next >= 0 {
				break
			}
		}
		if next >= 0 {
			break
		}
	}
	if next < 0 {
		t.Fatal("no leader")
	}
	r.h = r.hs[next]
	t.Logf("nodes remembered at the lead: %d, last heard %d ms ago", len(r.h.nodes), (r.now-r.h.nodes[0].heard)/1000)
	if no := r.newPool(next, 1); !strings.Contains(no, "yet to hear from node 2 and node 3 and node 4") {
		t.Errorf("refused %q, %d PGs", no, r.pgCount(1))
	}
}

// The leader itself stood still for longer than node_down_after, as a paused VM does: it heard nothing, so no node was silent.
func TestReviewALeaderThatStoodStillSizesNoPool(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(yetToOpen(n, 1, "", "", ""))
	}
	r.run(StepInterval)
	if no := r.newPool(0, 1); !strings.Contains(no, "still being read") {
		t.Fatalf("before: %q", no)
	}
	r.now += 2 * chunkstore.NodeDownAfter
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		r.h.OnEvent(ctx, &core.Event{Kind: core.EvResumed}, out)
	})
	r.drain()
	r.run(StepInterval)
	if no := r.newPool(0, 2); no == "" {
		t.Errorf("made with %d PGs, where 12 drives call for %d", r.pgCount(2), chunkstore.PGCountFor(12, 3))
	}
}

// A node restarts with three more drives, its last report from before the restart not yet node_down_after old.
func TestReviewANodeRestartedWithNewDrives(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 4; n++ {
		r.report(drives(n, 1, 1))
	}
	r.run(chunkstore.NodeDownAfter / 2)
	if no := r.newPool(0, 1); no == "" {
		t.Errorf("made with %d PGs, 2.5 s after the nodes' last reports", r.pgCount(1))
	}
}

// A leader that loses its lease and takes it again in its term keeps the start of its bound; one of a new term starts it anew.
func TestReviewTheBoundEndsUnderALeaseThatComesAndGoes(t *testing.T) {
	for _, gap := range []core.Tick{500_000, 1_500_000, 2_500_000, 3_500_000} {
		boundUnder(t, gap)
	}
}

func boundUnder(t *testing.T, gap core.Tick) {
	t.Helper()
	r, l := failedOver(t, func(n uint32) *NodeReport { return drives(n, 1, 1) }, false)
	led, term := r.h.ledAt, r.h.term
	lost := 0
	for r.now < led+chunkstore.NodeDownAfter {
		r.leasing = false
		r.run(gap)
		r.leasing = true
		if r.h.Control() == nil || !r.h.leased(&core.Context{Now: r.now, Raw: r.now, Pool: r.pool}) {
			lost++
		}
		r.run(1_000_000)
	}
	r.leasing = true
	r.run(1_000_000)
	if r.h.Control() == nil {
		t.Logf("gap %d: lost the lead; lost the lease %d times", gap, lost)
		return
	}
	t.Logf("gap %d: lease lost in %d of the checks, term %d then %d, ledAt %d then %d", gap, lost, term, r.h.term, led, r.h.ledAt)
	if no := r.newPool(l, 1); r.h.term == term && no != "" {
		t.Errorf("still refused: %q", no)
	}
}

// The refusal of a leader that heard none of 98 nodes stays readable.
func TestReviewTheRefusalNamesFewNodes(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	for n := uint32(2); n <= 99; n++ {
		r.report(drives(n, 1, 1))
	}
	r.run(3 * StepInterval)
	r.restart(0)
	r.lead()
	no := r.newPool(0, 1)
	if t.Logf("%d bytes: %.300s", len(no), no); len(no) > 1000 {
		t.Errorf("%d bytes", len(no))
	}
}

// A command that no wait can make valid is refused for itself, not told to wait.
func TestReviewAReservedPoolIsNotToldToWait(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.report(yetToOpen(2, 1, ""))
	r.run(StepInterval)
	an, _ := r.command(0, 1, Admin{Op: AdminPool, Pool: 0})
	if !strings.Contains(an.Refused, ErrReservedPool.Error()) {
		t.Errorf("refused %q", an.Refused)
	}
}
