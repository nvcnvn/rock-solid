package fsclient

import (
	"bytes"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A router output that carries both a Read's answer and a Txn's hands out both, though the Read's
// answer, an UNLINK's entry found, moves the UNLINK on to a call whose own pass through the router
// takes an output of its own.
func TestOneRouterOutputHandsOutAReadsAnswerAndATxns(t *testing.T) {
	r := newFSRun(t, 2, plants{})
	var tok, ino uint64
	var key []byte
	for tok == 0 {
		if r.s.Time() >= runFor {
			t.Fatal("no setup UNLINK read its entry")
		}
		r.faults()
		r.s.Step()
		r.tend()
		g := r.ds[0].g
		for _, k := range slices.Sorted(maps.Keys(g.reads)) {
			h := g.reads[k]
			if w, ok := g.m.waits[h.token]; ok && w.o.req.Opcode == fuseproto.OpUnlink {
				for _, f := range r.files {
					if f.name == string(w.o.req.Name) {
						tok, ino, key = k, f.ino, bytes.Clone(h.rd.Start)
					}
				}
			}
		}
	}
	const other = ^uint64(0)
	d := r.ds[0]
	g := d.g
	g.txns[other] = sentTxn{token: other}
	before := len(g.reads) + len(g.txns)
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			g.routed(d.ctx, func(o *meta.RouterOutput) {
				o.Reads = append(o.Reads, meta.ReadAnswer{Token: tok, KVs: []meta.KV{{Key: key, Value: meta.AppendEntry(nil, ino, meta.ModeFile)}}})
				o.Answers = append(o.Answers, meta.Answer{Token: other, Result: meta.Result{FailedCheck: -1}})
			})
		})
	})
	if _, ok := g.txns[other]; ok {
		t.Fatal("the Txn's answer was lost")
	}
	if after := len(g.reads) + len(g.txns); after < before-1 {
		t.Fatalf("the UNLINK went on to nothing: %d reads and Txns in flight, %d before", after, before)
	}
}

// A daemon started while every replica's node is down is handed a membership that names no
// replica's loop, as a control plane leaves out nodes down past node_down_after; once they are all
// up again it is handed the whole membership, so a Read it sends to a replica, as to the new owner
// that asks it to re-register, goes to the replica's loop rather than the node's loop 0, which
// never answers.
func TestADaemonStartedWithEveryReplicaDownLearnsTheirLoopsOnceTheyAreUp(t *testing.T) {
	r := newFSRun(t, 1, plants{})
	for i := range uint32(3) {
		r.s.CrashRandom(i)
	}
	r.s.CrashRandom(firstClient)
	r.s.Restart(firstClient)
	for i := range uint32(3) {
		r.s.Restart(i)
	}
	d := r.ds[0]
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, func() {}) })
	for i := range 3 {
		at := core.NodeID{Node: uint32(i), Loop: 1}
		if !slices.ContainsFunc(d.g.disks, func(a meta.DiskAddr) bool { return a.Disk == metaDisk(i) && a.At == at }) {
			t.Errorf("replica %d is up, but the daemon's membership names no loop of its node: %+v", i, d.g.disks)
		}
	}
}
