package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// pg is the PG of the pool r checks.
func (r *primaryRun) pg() core.PGID {
	if r.second {
		return secondPG
	}
	return pg0
}

// addPool gives r a second pool to check: the same chunk IDs, written by clients of their own, held to the same
// invariants. The levers stay the first pool's PG's, its disks' marks, crashes, formats and drains moving both.
func (r *primaryRun) addPool() {
	r.other = &primaryRun{c: r.c, a: r.a, second: true, rng: core.NewRand(r.rng.Fork().Uint64()), chunks: r.chunks, ops: map[core.RequestID]faultOp{},
		version: map[core.RequestID][]uint64{}, kept: map[uint32][]keptChunk{}, tainted: r.tainted, sent: map[[2]uint64]Update{},
		acked: map[blockVersion][]byte{}, errs: r.errs, span: r.span}
}

// each calls do with the check of each pool.
func (r *primaryRun) each(do func(*primaryRun)) {
	do(r)
	if r.other != nil {
		do(r.other)
	}
}

// addClients adds two clients of the pool of, r or its other, each to send writes writes.
func (r *primaryRun) addClients(of *primaryRun, writes int) {
	for range 2 {
		pc := &primaryClient{r: of, rng: of.rng.Fork(), left: writes, pipe: 8, at: map[core.RequestID]core.Tick{}, session: uint64(len(r.clients) + 1), sends: map[core.RequestID]int{}}
		r.clients = append(r.clients, pc)
		r.c.addClient(pc)
	}
}

// TestPeeringKeepsAcknowledgedWritesAcrossPrimaries, on the real control plane in the odd seeds, with a second pool of
// 1, 2 or 4 PGs on the same four disks, its clients writing the same chunk IDs: every invariant of the run holds in
// each pool, whatever the other wrote under the same ID and version.
func TestPeeringKeepsAcknowledgedWritesInTwoPools(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if _, err := runPrimaryRunIn(t, seed, nil, false, 2, seed%2 == 1, false, true, nil, otherPGs(seed)); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
