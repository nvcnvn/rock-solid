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
	g.txns[other] = other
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
