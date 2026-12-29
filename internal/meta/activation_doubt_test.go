package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Every doubtful report to a new leader that has heard nobody: what may be recorded is only an interval the table started, and the past
// intervals from it on stay.
func TestANewLeaderRecordsOnlyIntervalsTheTableStarted(t *testing.T) {
	r, in := poolRun(t)
	for n := range uint32(5) {
		r.heartbeat(&NodeReport{Node: n, Meta: true, Release: 2})
	}
	if err := r.ctl.SetFormat(2); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	old := *r.ctl.Table()
	pg := uint32(slices.IndexFunc(old.Pools[0].PGs, func(e chunkstore.PGEntry) bool {
		return slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == 5 })
	}))
	stale := activation(&old, pg)
	r.fail(5)
	r.settle(in)
	before := r.ctl.Table().Pools[0].PGs[pg]
	if before.Interval <= stale.Interval || before.Activated >= stale.Interval {
		t.Fatalf("no superseded interval: %+v", before)
	}
	entry := func() chunkstore.PGEntry { return r.ctl.Table().Pools[0].PGs[pg] }
	with := func(f func(a *chunkstore.PGReport)) []byte {
		a := activation(r.ctl.Table(), pg)
		f(&a)
		return chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{a}, Recovered: []chunkstore.PGReport{a}, Disks: []chunkstore.DiskState{{Log: logOf(4)}}})
	}
	cut := with(func(*chunkstore.PGReport) {})
	for _, tc := range []struct {
		name  string
		frame []byte
	}{
		{"an interval not started", with(func(a *chunkstore.PGReport) { a.Interval++ })},
		{"another PG count", with(func(a *chunkstore.PGReport) { a.PGCount *= 2 })},
		{"a PG past the count", with(func(a *chunkstore.PGReport) { a.PG.Index = a.PGCount + 7 })},
		{"an unknown pool", with(func(a *chunkstore.PGReport) { a.PG.Pool = 9 })},
		{"interval 0", with(func(a *chunkstore.PGReport) { a.Interval = 0 })},
		{"cut short", cut[:len(cut)-5]},
	} {
		r.failover()
		epoch := r.ctl.Table().Epoch
		r.event(4, tc.frame)
		if r.ctl.unrecorded() {
			t.Errorf("%s: brings the step forward", tc.name)
		}
		in.Now = r.now
		r.settle(in)
		if e := entry(); e.Activated != before.Activated || r.ctl.Table().Epoch != epoch {
			t.Errorf("%s: %+v at epoch %d, was %d", tc.name, e, r.ctl.Table().Epoch, epoch)
		}
	}
	// the superseded interval, from the node whose disk is down since, twice
	r.failover()
	frame := chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{stale, stale}, Disks: []chunkstore.DiskState{{Log: logOf(4)}}})
	r.event(4, frame)
	r.event(4, frame)
	r.settle(in)
	e := entry()
	t.Logf("superseded: %+v", e)
	if e.Interval != before.Interval || e.Activated != stale.Interval || !slices.ContainsFunc(e.Past, func(p chunkstore.PastInterval) bool { return p.Interval == stale.Interval }) {
		t.Errorf("superseded interval %d recorded as %+v", stale.Interval, e)
	}
	if r.disk(5).Up {
		t.Error("disk 5 marked up by a node not heard")
	}
	// then the current one, then the old one again: no way back
	r.event(77, with(func(*chunkstore.PGReport) {}))
	r.settle(in)
	if e = entry(); e.Activated != e.Interval || e.Recovered {
		t.Errorf("current interval by an unknown node: %+v", e)
	}
	r.event(4, frame)
	r.settle(in)
	if e = entry(); e.Activated != e.Interval {
		t.Errorf("back to %d", e.Activated)
	}
}

func quickHost(t *testing.T, pgs uint32) (*hostRun, func(pg uint32, more core.Tick), func() int) {
	r := newHostRun(t)
	r.lead()
	r.report(&NodeReport{Node: 2, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 3}}})
	r.run(StepInterval * 3)
	if err := r.h.Control().SetPool(1, spec(1, pgs), []chunkstore.Disk{{ID: 1, Node: 2, Blocks: 1 << 20}}); err != nil {
		t.Fatal(err)
	}
	r.run(StepInterval * 3)
	send := func(pg uint32, hung core.Tick) {
		t.Helper()
		a := activation(r.h.Control().Table(), pg)
		var m core.Msg
		if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{a}}), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			r.h.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 2, Loop: 3}, Msg: m}, out)
		})
		if hung == 0 {
			r.drain()
		}
	}
	recorded := func() (n int) {
		for _, e := range r.h.Control().Table().Pools[0].PGs {
			if e.Activated == e.Interval {
				n++
			}
		}
		return n
	}
	return r, send, recorded
}

// tick1 moves the clock 1 ms and fires the step timer when due, as a loop does.
func (r *hostRun) tick1(hold bool) {
	r.now += 1000
	if r.now >= r.h.stepAt {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			r.h.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: StepTimer}, out)
		})
	}
	if hold {
		r.drainHolding(0)
	} else {
		r.drain()
	}
}

// Reports that never pause, one each ms, put off no table: each PG is recorded within one ActivationWait and a ms.
func TestAStreamOfReportsPutsOffNoTable(t *testing.T) {
	const pgs = 256
	r, send, recorded := quickHost(t, pgs)
	from := r.h.Control().Table().Epoch
	for pg := range uint32(pgs) {
		send(pg, 0)
		r.tick1(false)
		if want := int(pg) + 1 - int(ActivationWait/1000) - 1; recorded() < want {
			t.Fatalf("%d ms in, %d recorded, want %d", pg, recorded(), want)
		}
	}
	t.Logf("%d tables over %d ms", r.h.Control().Table().Epoch-from, pgs)
}

// The leader's log takes 300 ms over a commit: what is reported meanwhile brings no step forward, and goes out in one table at once behind it.
func TestASlowCommitCarriesWhatIsReportedMeanwhile(t *testing.T) {
	r, send, recorded := quickHost(t, 64)
	send(0, 0)
	for r.h.Control().pending == nil {
		r.tick1(true)
	}
	from := r.h.Control().Table().Epoch
	for i := range uint32(300) {
		at := r.h.stepAt
		send(1+i%60, 1)
		if r.h.stepAt != at {
			t.Fatalf("%d ms into the commit a report brings the step forward", i)
		}
		r.tick1(true)
	}
	if recorded() != 0 {
		t.Fatal("recorded with the log held")
	}
	r.drain()
	if n, made := recorded(), r.h.Control().Table().Epoch-from; n != 61 || made != 2 {
		t.Errorf("%d recorded in %d tables once the log answers, want 61 in 2", n, made)
	}
}

// The leader loses its lead inside the wait: the timer left behind does nothing, a report is dropped, and a stale timer before stepAt does nothing.
func TestALeadLostInsideTheWaitMakesNoTable(t *testing.T) {
	r, send, _ := quickHost(t, 16)
	for r.h.stepAt <= r.now+2*ActivationWait {
		r.tick1(false)
	}
	left := r.h.stepAt
	ctl := r.h.ctl
	send(0, 0)
	if r.h.stepAt != r.now+ActivationWait {
		t.Fatalf("stepAt %d at %d", r.h.stepAt, r.now)
	}
	r.h.ctl = nil
	for r.now < left {
		r.tick1(false)
	}
	if r.h.ctl != nil || ctl.pending != nil {
		t.Fatal("the dropped Control stepped")
	}
	at := r.h.stepAt
	if at <= r.now {
		t.Fatalf("no step armed: %d at %d", at, r.now)
	}
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		r.h.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: StepTimer}, out)
	})
	if r.h.stepAt != at {
		t.Error("the timer left behind stepped")
	}
}

// A new leader takes no recovered report from a node it has not heard: the leaving member stays.
func TestANewLeaderTakesNoRecoveredReportFromANodeItHasNotHeard(t *testing.T) {
	r, in := poolRun(t)
	r.now += 1
	r.fail(5)
	r.settle(in)
	for range int(chunkstore.RefillAfter/sec) + 3 {
		r.run(sec, 4)
		r.settle(in)
	}
	pg := slices.IndexFunc(r.ctl.Table().Pools[0].PGs, func(e chunkstore.PGEntry) bool {
		return !e.Recovered && (len(e.Left) > 0 || slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Leaving }))
	})
	if pg < 0 {
		t.Fatalf("no PG recovering: %+v", r.ctl.Table().Pools[0].PGs)
	}
	r.failover()
	a := activation(r.ctl.Table(), uint32(pg))
	r.event(0, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{a}, Recovered: []chunkstore.PGReport{a}}))
	r.settle(in)
	e := r.ctl.Table().Pools[0].PGs[pg]
	if e.Activated != e.Interval || e.Recovered {
		t.Errorf("recorded as %+v", e)
	}
}
