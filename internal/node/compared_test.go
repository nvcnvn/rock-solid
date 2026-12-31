package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// metaReplicas is each metadata replica that runs on a storage node, with its node.
func (r *nodesRun) metaReplicas() (shs []*meta.Shard, nodes []uint32) {
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				continue
			}
			for _, a := range dm.dl.D.metas {
				if a != nil && a.Err() == nil && a.Shard() != nil {
					shs, nodes = append(shs, a.Shard()), append(nodes, sr.id)
				}
			}
		}
	}
	return shs, nodes
}

// The upgrade's walk marks a node, restarts it and ends the mark once it answers under its new run.
// Storage nodes hear of a mark once a second, so none may hear of one this short: the group with a
// voter on the node compares all the same, or the walk of a healthy cluster stops at --wait.
func TestAQuickRestartIsCompared(t *testing.T) {
	const away = core.Tick(100_000)
	replayed := 0
	for seed := uint64(1); seed <= 6; seed++ {
		r, w := newFlapRun(t, seed)
		step := func(within core.Tick, done func() bool) bool {
			return r.until(within, func() bool { w.step(); return done() })
		}
		never := func() bool { return false }
		step(5_000_000+core.Tick(seed)*137_000, never)
		shs, nodes := r.metaReplicas()
		if len(shs) != 3 {
			t.Fatalf("seed %d: %d metadata replicas", seed, len(shs))
		}
		node, past := uint32(0), uint64(0)
		for i, sh := range shs {
			if _, id := sh.Name(); sh.Raft().Leader() != id {
				node = nodes[i]
			}
			past = max(past, sh.Raft().Status().Commit)
		}
		mark := func(end bool) {
			r.onCtl(func(ctx *core.Context, c *meta.Control) {
				if err := c.Maintenance(ctx.Now, node, maintFor, end, false); err != nil {
					t.Fatalf("seed %d: end %v: %v", seed, end, err)
				}
			})
			if !step(5*Interval, func() bool { return len(r.vs[r.leader()].h.Control().Maintained(nil)) > 0 != end }) {
				t.Fatalf("seed %d: the mark never committed, end %v", seed, end)
			}
		}
		mark(false)
		r.crash(node, away, r.s.Time()+away)
		step(away+20_000, never)
		mark(true)
		if !step(30_000_000, func() bool {
			shs, nodes := r.metaReplicas()
			if len(shs) != 3 {
				return false
			}
			first := shs[0].Raft().Check()
			for i, sh := range shs {
				if sh.Replayed() {
					ctx := r.s.Node(nodes[i]).Context()
					if f := replicaFacts(&ctx, sh, 1, nil, nil)[0]; !f.CheckReplayed {
						t.Fatalf("seed %d: the facts call a marker of the log the replica started with new: %+v", seed, f)
					}
					replayed++
				}
				if k := sh.Raft().Check(); k.Index <= past || k.Index != first.Index || k.Hash != first.Hash || nodes[i] == node && sh.Replayed() {
					return false
				}
			}
			return true
		}) {
			t.Errorf("seed %d: 30 s after node %d restarted, no marker past %d was compared", seed, node, past)
		}
	}
	if replayed == 0 {
		t.Error("no replica applied a marker of its log again")
	}
}

// A replica that stopped for good hashes nothing, and its facts say so as this build's do: without
// Checks the upgrade's walk would take it for an older build's, and go on.
func TestAStoppedReplicasFactsReportChecks(t *testing.T) {
	r, w := newFlapRun(t, 1)
	r.until(5_000_000, func() bool { w.step(); return false })
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			for _, a := range dm.dl.D.metas {
				if a == nil {
					continue
				}
				ctx := r.s.Node(sr.id).Context()
				a.Mail(&ctx, &loop.Mail{Kind: loop.MailRun, Pieces: [][]byte{{0xff}}}, nil)
				var f ops.Facts
				dm.dl.D.Facts(&ctx, &f)
				if len(f.Replicas) != 1 || f.Replicas[0].Error == "" || !f.Replicas[0].Checks {
					t.Fatalf("the facts give %+v", f.Replicas)
				}
				return
			}
		}
	}
	t.Fatal("no metadata replica")
}
