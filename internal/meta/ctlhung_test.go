package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A control-plane leader whose disk hangs, its host running and renewing its leases, so its
// followers' grants never lapse, takes a Txn it can never make durable. Another voter leads with a
// Control and answers a Txn within 5 s.
func TestAControlPlaneLeaderWhoseDiskHangsIsReplaced(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.renewing = true })
	hung := r.controlled()
	r.txnHolding(hung, hung, 9)
	for start := r.now; r.now-start < 5_000_000; {
		r.runHolding(raftshard.TickInterval, hung)
		for i, h := range r.hs {
			if i != hung && h.Control() != nil && r.txnHolding(i, hung, 10) {
				return
			}
		}
	}
	t.Fatal("5 s after the leader's disk hung, no other voter leads and answers a Txn")
}

// txnHolding hands host i a Txn from a storage node, holding host hung's disk actions, and reports
// whether host i answered it.
func (r *hostRun) txnHolding(i, hung int, token uint64) bool {
	r.t.Helper()
	var m core.Msg
	tx := Txn{Ops: []Op{Put(attr(1, 2, 1), b("v"))}}
	if err := EncodeTxn(r.pool, hostGroup, token, &tx, &m); err != nil {
		r.t.Fatal(err)
	}
	r.sent = r.sent[:0]
	r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
		r.hs[i].OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: hostNode, Msg: m}, out)
	})
	for range 20 {
		r.drainHolding(hung)
		for _, s := range r.sent {
			var a Answer
			if DecodeAnswer(r.pool, &s.Msg, &a) == nil && a.Token == token && a.Err == nil {
				return true
			}
		}
		r.runHolding(raftshard.TickInterval, hung)
	}
	return false
}

// runHolding is run with every disk action of host hung held, as its drive's I/O never returns
// while its host runs.
func (r *hostRun) runHolding(d core.Tick, hung int) {
	for end := r.now + d; r.now < end; {
		r.now += raftshard.TickInterval
		for i := range r.hs {
			for _, timer := range []core.TimerID{1, StepTimer, chunkstore.LeaseTimer} {
				r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
					r.onEvent(i, ctx, &core.Event{Kind: core.EvTimer, Timer: timer}, out)
				})
				r.drainHolding(hung)
			}
		}
	}
}

// drainHolding is drain, leaving host hung's disk actions queued.
func (r *hostRun) drainHolding(hung int) {
	r.t.Helper()
	for {
		k := slices.IndexFunc(r.work, func(w hostWork) bool { return w.a.Kind == core.ActNetSend || w.at != hung })
		if k < 0 {
			return
		}
		w := r.work[k]
		r.work = slices.Delete(r.work, k, k+1)
		ev := core.Event{Kind: core.EvNetRecv, Peer: voterNode(uint64(w.from) + 1), Msg: w.a.Msg}
		if w.a.Kind != core.ActNetSend {
			ev = r.disks[w.at].Execute(r.pool, &w.a)
		}
		r.do(w.at, func(ctx *core.Context, out *CtlHostOutput) { r.onEvent(w.at, ctx, &ev, out) })
	}
}
