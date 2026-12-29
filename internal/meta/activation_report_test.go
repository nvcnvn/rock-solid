package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

func activation(t *chunkstore.Table, pg uint32) chunkstore.PGReport {
	p := &t.Pools[0]
	return chunkstore.PGReport{PGFields: chunkstore.PGFields{Epoch: t.Epoch, PG: core.PGID{Pool: p.ID, Index: pg}, Interval: p.PGs[pg].Interval}, PGCount: uint32(len(p.PGs))}
}

// A new leader records an activation that a node reports before its first heartbeat to it: every up member persisted the interval, whoever
// says so. It takes nothing else from that report, so the disk in it stays silent; and nothing at all from a node it knows to run a release below the format level.
func TestANewLeaderTakesAnActivationFromANodeItHasNotHeard(t *testing.T) {
	r, in := poolRun(t)
	for n := range uint32(5) {
		r.heartbeat(&NodeReport{Node: n, Meta: true, Release: 2})
	}
	if err := r.ctl.SetFormat(2); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.failover()
	r.heartbeat(&NodeReport{Node: 1, Meta: true, Release: 1})
	send := func(node, pg uint32) {
		r.event(node, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{activation(r.ctl.Table(), pg)},
			Disks: []chunkstore.DiskState{{Log: logOf(node), Failed: true}}}))
		r.settle(in)
	}
	recorded := func(pg uint32) bool {
		e := r.ctl.Table().Pools[0].PGs[pg]
		return e.Activated == e.Interval
	}
	if recorded(3) || recorded(4) {
		t.Fatal("recorded before any report")
	}
	send(0, 3)
	if !recorded(3) {
		t.Error("an activation from a node not heard yet is dropped")
	}
	if !r.disk(1).Up {
		t.Error("a node not heard yet had its disk marked down by its report")
	}
	send(1, 4)
	if recorded(4) {
		t.Error("an activation from a node below the format level is recorded")
	}
	r.now += chunkstore.NodeDownAfter + sec
	send(1, 4)
	if recorded(4) {
		t.Error("an activation from a node below the format level, silent since, is recorded")
	}
}

// 256 PGs that peer after a restart report over 50 ms: the leader records the first within two ActivationWaits, not at the end of a StepInterval, and
// all of them in one table each ActivationWait, not one table each PG. The same reports again make no table.
func TestTheLeaderRecordsActivationsAsTheyComeInAFewTables(t *testing.T) {
	const pgs, over = 256, 50_000
	r := newHostRun(t)
	r.lead()
	r.report(&NodeReport{Node: 2, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 3}}})
	r.run(StepInterval * 3)
	if err := r.h.Control().SetPool(1, spec(1, pgs), []chunkstore.Disk{{ID: 1, Node: 2, Blocks: 1 << 20}}); err != nil {
		t.Fatal(err)
	}
	r.run(StepInterval * 3)
	recorded := func() (n int) {
		for _, e := range r.h.Control().Table().Pools[0].PGs {
			if e.Activated == e.Interval {
				n++
			}
		}
		return n
	}
	send := func(pg uint32) {
		t.Helper()
		var m core.Msg
		rp := chunkstore.Report{ID: 1, Activations: []chunkstore.PGReport{activation(r.h.Control().Table(), pg)}}
		if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendReport(nil, &rp), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		r.recv(core.NodeID{Node: 2, Loop: 3}, m)
	}
	for r.h.stepAt != r.now+StepInterval {
		r.run(ActivationWait)
	}
	from := r.h.Control().Table().Epoch
	const batches uint64 = over / uint64(ActivationWait)
	for b := range batches {
		for pg := b * pgs / batches; pg < (b+1)*pgs/batches; pg++ {
			send(uint32(pg))
		}
		r.run(ActivationWait)
		if b == 1 && recorded() == 0 {
			t.Error("no activation recorded two waits after the first report")
		}
	}
	r.run(ActivationWait)
	if n := recorded(); n != pgs {
		t.Errorf("%d of %d PGs recorded one wait after the last report", n, pgs)
	}
	made := r.h.Control().Table().Epoch - from
	t.Logf("%d activations over %d ms: %d tables", pgs, over/1000, made)
	if made > batches+1 {
		t.Errorf("%d tables for %d activations over %d ms, want at most %d", made, pgs, over/1000, batches+1)
	}
	at := r.h.stepAt
	send(0)
	if r.h.stepAt != at {
		t.Error("an activation the table records brings the step forward")
	}
	for _, a := range r.sent {
		free(&core.Context{Pool: r.pool}, &a.Msg)
	}
}
