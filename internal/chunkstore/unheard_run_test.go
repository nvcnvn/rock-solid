package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invDeadNeverTaken = "no primary orders a write under a request ID its client gave up"

// unheardFlips has each disk's primary, on its own and every 50 to 550 ms, count its pool full but for mounts not heard from
// or with room, and holds the request IDs that clients gave up against every version a primary has in hand.
type unheardFlips struct {
	rng  *core.Rand
	next []core.Tick
	on   []bool
	dead map[core.RequestID]bool
	took map[core.RequestID]uint64
	err  error
}

// watch notes the request IDs that cl has given up once the call it returns is made.
func (u *unheardFlips) watch(cl *Client) func() {
	if u == nil {
		return func() {}
	}
	had := map[int32]clientOp{}
	for _, s := range cl.writes {
		had[s] = cl.ops[s]
	}
	return func() {
		for s, was := range had {
			if int(s) < len(cl.ops) && cl.ops[s].token == was.token && cl.ops[s].chunk == was.chunk && cl.ops[s].id != was.id {
				u.dead[was.id] = true
			}
		}
	}
}

func (u *unheardFlips) tend(r *readRun) {
	if u == nil {
		return
	}
	c := r.d.rcluster
	for d := range c.reps {
		if u.next == nil {
			u.next, u.on = make([]core.Tick, len(c.reps)), make([]bool, len(c.reps))
		}
		if c.s.Time() >= u.next[d] {
			u.next[d], u.on[d] = c.s.Time()+50_000+core.Tick(u.rng.Below(500_000)), u.rng.Chance(1, 2)
		}
		rep, blocks := c.reps[d], uint64(0)
		if u.on[d] {
			blocks = 4 << 20
		}
		rep.SetPool(testPool, Pool{WriteLimit: 90})
		for _, id := range c.ids {
			rep.SetDisk(id, 1<<20, 0)
		}
		rep.SetGrants(testPool, blocks, blocks)
	}
	for id, v := range u.took {
		if u.dead[id] && u.err == nil {
			u.err = fmt.Errorf("%s: write %d, given up, was ordered as %#x", invDeadNeverTaken, id, v)
		}
	}
}

func (u *unheardFlips) ordered(rep *Replica) {
	if u == nil {
		return
	}
	for i := range rep.vers {
		if v := &rep.vers[i]; !v.recover && v.ordered {
			u.took[v.msgID] = v.u.Version
		}
	}
}

func flipRun(t *testing.T, seed uint64, plant clientPlants) (gaveUp int, dups bool, err error) {
	var u *unheardFlips
	err = runReadRun(t, seed, true, true, &readPlant{set: func(r *readRun) {
		u = &unheardFlips{rng: core.NewRand(seed ^ 0x508547), dead: map[core.RequestID]bool{}, took: map[core.RequestID]uint64{}}
		r.unheard, r.clientPlant, r.oldTable, dups = u, plant, seed%3 == 0, r.d.rcluster.cl.dups
		r.d.rcluster.inv.Register(invDeadNeverTaken, func() error { return u.err })
	}})
	return len(u.dead), dups, err
}

// The fence run of the chunk clients with pools that fill up and empty for mounts not heard from: beside lost connections,
// crashes, moved primaries and a fence, no write is taken under a request ID its client gave up. That needs the driver
// contract, by which a message arrives once: a seed whose network delivers messages twice is only counted. Every other seed gives
// each ID up at once, as few writes ever wait for a window.
func TestAGivenUpIDIsNeverTakenAcrossFaults(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		n, dups, err := flipRun(t, seed, clientPlants{renewAtOnce: seed%2 == 1})
		if err != nil && !dups {
			t.Fatalf("seed %d: %v", seed, err)
		}
		t.Logf("seed %d: %d IDs given up, dups %v: %v", seed, n, dups, err)
	})
}

// Each limit of the rule, taken out, breaks it in the run.
func TestPlantedRenewalsBreakTheGivenUpIDs(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name  string
		plant clientPlants
	}{{"sent more than once", clientPlants{renewResent: true, renewAtOnce: true}}, {"a refusal that is not untaken", clientPlants{renewRefused: true, renewAtOnce: true}}} {
		hit := 0
		for seed := range uint64(12) {
			if _, dups, err := flipRun(t, seed, p.plant); !dups && breaksDead(err) {
				hit++
			}
		}
		if t.Logf("%s: %d of 12 seeds", p.name, hit); hit == 0 {
			t.Errorf("%s: no seed broke the rule", p.name)
		}
	}
}

func breaksDead(err error) bool { ok, _ := breaks(err, invDeadNeverTaken); return ok }
