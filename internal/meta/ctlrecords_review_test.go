package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// TestCtlVoterRecordsChangedWhileTheirRewriteWaitsOnThePoolRestart: a checkpoint starts the
// records owner's full rewrite while the pool has no buffer for its blob, so the rewrite waits,
// sized for the set it began on; a peer is then recorded, and the set at index 1 is replaced in
// the storage before the rewrite cuts its blob. Once the pool frees, the rewrite goes out, and a
// restart must replay it and load both peers.
func TestCtlVoterRecordsChangedWhileTheirRewriteWaitsOnThePoolRestart(t *testing.T) {
	r := compactingRun(t, 0)
	h := r.hs[0]
	record := func(node uint32) {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			p := h.recs.peer(node)
			p.log, p.heard, p.ver = 9, true, 0
			h.fail(h.writeRecords(ctx), out)
		})
		r.run(StepInterval)
	}
	record(100)
	if h.recs.durable == 0 || h.recs.flight {
		t.Fatalf("records durable %d, in flight %v", h.recs.durable, h.recs.flight)
	}
	hog, err := r.pool.Alloc(r.pool.Available())
	if err != nil {
		t.Fatal(err)
	}
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		h.fail(h.disk.Rewrite(ctx, h.disk.Log.DurableLSN(), &h.lout), out)
	})
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		p := h.recs.peer(101)
		p.log, p.heard, p.ver = 9, true, 0
		h.fail(h.writeRecords(ctx), out)
	})
	r.pool.Free(hog)
	for range 20 {
		r.run(StepInterval)
	}
	if h.recs.flight {
		t.Fatal("the records write never went out")
	}
	r.restart(0)
	r.run(StepInterval)
	if p := r.hs[0].recs.peers; len(p) != 2 {
		t.Fatalf("after a restart the records are %+v, want peers 100 and 101", p)
	}
}
