package meta

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

func (f flightPunch) sameChunk(g flightPunch) bool {
	return f.p.Inode == g.p.Inode && f.p.Index == g.p.Index && f.p.Incarnation == g.p.Incarnation
}

// leaveLate has the purgers leave the files of the punches not answered within patience, as node's leaveLate
// does. Such a punch stays in the network, one of a chunk at most: the one before it is lost.
func (r *purgeRun) leaveLate() {
	for i := 0; i < len(r.flight) && r.patience > 0; i++ {
		f := r.flight[i]
		m := r.reps[f.rep]
		if f.left || r.s.Time() < f.since+r.patience || !r.s.Node(uint32(f.rep)).Up() || m.gen != f.gen {
			continue
		}
		r.leaves++
		r.outdate(f)
		i = slices.IndexFunc(r.flight, func(g flightPunch) bool { return g.p.Token == f.p.Token && g.rep == f.rep && g.gen == f.gen })
		r.flight[i].left = true
		r.s.Node(uint32(f.rep)).Call(m.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			m.out.Reset()
			m.sv.PunchLeft(f.p.Token, LeftSilent)
			return m.finish(ctx, acts)
		})
	}
}

// outdate drops the punches of f's chunk and term that were given up, which its store answers stale once it took
// f, and reports whether there was one.
func (r *purgeRun) outdate(f flightPunch) bool {
	n := len(r.flight)
	r.flight = slices.DeleteFunc(r.flight, func(g flightPunch) bool { return g.left && g.sameChunk(f) })
	return len(r.flight) < n
}

func newLeavingRun(t testing.TB, seed uint64) *purgeRun {
	r := newPurgeRun(t, seed, purgePlants{}, false, slewedClocks)
	r.patience = 4 * purgeHop
	return r
}

// The purge run with a purger that leaves a file on its list once a punch of it takes long, while its leader
// fails over and stores restart: what it left lands late, before the file is tried again or never.
func TestConformPurgeLeaves(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newLeavingRun(t, seed)
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		t.Logf("seed %d: the purger left a file %d times", seed, r.leaves)
		r.conform.write(t, fmt.Sprintf("purge-leaves-%d", seed))
	})
}
