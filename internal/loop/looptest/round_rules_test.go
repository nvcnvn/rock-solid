package looptest

import (
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// TestRoundsKeepTheirRules runs a seed's shape: up to 8 producer loops or the shards on the owner,
// up to 32 shards a loop, a proposal gap, a round cap, and at times an owner pool with room for
// one batch's copy. Invariants hold at every step; at the end every proposal is durable, the
// trace keeps the round rules, and every buffer is back in its pool.
func TestRoundsKeepTheirRules(t *testing.T) {
	seeds.Run(t, 1, 20, func(seed uint64) { roundRulesRun(t, seed) })
}

// Seeds that found bugs: 1297, 2641, 3544 and 3846, a shard's batch larger than the room the
// filler left in the owner's pool, which waited for that room forever.
func TestRoundsKeepTheirRulesRegressionSeeds(t *testing.T) {
	for _, seed := range []uint64{1297, 2641, 3544, 3846} {
		roundRulesRun(t, seed)
	}
}

func roundRulesRun(t *testing.T, seed uint64) {
	rnd := rand.New(rand.NewPCG(seed, 0))
	n, perLoop := rnd.IntN(9), 1+rnd.IntN(32)
	proposals, gap := 50+rnd.IntN(250), core.Tick(5+rnd.IntN(200))
	maxRecord := []uint64{0, 64 << 10, 256 << 10}[rnd.IntN(3)]
	r := newRoundRig(t, seed, n, perLoop, proposals, gap, maxRecord)
	defer r.close()
	before := make([]int, len(r.pools))
	for i, p := range r.pools {
		before[i] = p.(*sim.Pool).Available()
	}
	filler := core.NoBuf
	if n > 0 && rnd.IntN(3) == 0 {
		pool := r.pools[n]
		// The room left is a loop's largest batch: every proposal it makes, in one round, each
		// shard's record rounded up to a block. A batch waits until all of it fits, so one larger
		// than the room would wait forever.
		room := proposals*proposal/core.BlockSize + perLoop
		var err error
		if filler, err = pool.Alloc(before[n] - room*core.BlockSize); err != nil {
			t.Fatal(err)
		}
	}
	r.run(t)
	if filler != core.NoBuf {
		r.pools[n].Free(filler)
	}
	checkRounds(t, r, n)
	made := 0
	for _, stubs := range r.shards {
		for _, st := range stubs {
			made += st.durable
		}
	}
	if want := proposals * max(n, 1); made != want {
		t.Fatalf("seed %d: %d of %d proposals durable", seed, made, want)
	}
	for i, p := range r.pools {
		if got := p.(*sim.Pool).Available(); got != before[i] {
			t.Fatalf("seed %d: loop %d's pool has %d bytes free, %d before the run", seed, i, got, before[i])
		}
	}
}
