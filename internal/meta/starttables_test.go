package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A new control-plane leader must commit a session-table Txn of its own before it serves
// session starts or fetches, and while the placement table changes at every step it never
// proposes that head-only Txn, so a daemon's start sent again unchanged is never taken or
// answered, however long it waits.
func TestAStartIsAnsweredWhileThePlacementTableKeepsChanging(t *testing.T) {
	r, in := poolRun(t)
	r.failover()
	const req = 7
	pg := core.PGID{Pool: 1}
	started := false
	for range 100 {
		r.tick(sec / 10)
		pin := !r.ctl.Table().Pools[0].PGs[0].Pinned
		if err := r.ctl.Edit(chunkstore.Edit{PG: pg, Pinned: pin}); err != nil {
			t.Fatal(err)
		}
		// As CtlHost.startSession does, a start is staged only while the Control serves.
		if r.ctl.Serves(r.at(), true) {
			r.ctl.StartSession(3, req)
		}
		in.Raw, in.Leased = r.raw, true
		if !r.settle(in) {
			t.Fatal("a placement edit committed no table")
		}
		if len(r.out.Started) > 0 {
			started = true
			break
		}
	}
	if !started {
		t.Fatal("a start sent to a new leader that changed its placement table at each of 100 steps was never taken or answered")
	}
}
