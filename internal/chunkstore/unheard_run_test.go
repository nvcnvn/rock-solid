package chunkstore

import (
	"fmt"
	"slices"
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

// waits reports whether the client holds a write under id.
func (w *clientWriter) waits(id core.RequestID) bool {
	return slices.ContainsFunc(w.cl.writes, func(s int32) bool { return w.cl.ops[s].id == id })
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
// contract, by which a message arrives once: a seed whose network delivers messages twice is only counted.
func TestAGivenUpIDIsNeverTakenAcrossFaults(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		n, dups, err := flipRun(t, seed, clientPlants{})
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
	}{{"sent more than once", clientPlants{renewResent: true}}, {"a refusal that is not untaken", clientPlants{renewRefused: true}}} {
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

// A write that waits twice-sent holds the window, and every retry of the writes refused as untaken takes an ID of it: with
// waits of them, how many new writes of other programs the placement group still takes before it stops.
func idsLeft(t *testing.T, waits int, plant clientPlants) (rounds, fresh int) {
	h := newPlantedTClient(t, rtable(2, 2), plant)
	untaken := Response{Kind: KindReply, Status: StatusUntaken, Epoch: h.c.Epoch(), Interval: 1}
	h.write(1, offIn(0), []byte("stuck"))
	h.updates()
	h.at(h.ctx.Now + ClientResendAfter)
	if _, as := h.updates(); len(as) != 1 {
		t.Fatalf("%d sends of the stuck write", len(as))
	}
	for i := range waits {
		h.write(uint64(10+i), offIn(0)+uint64(i+1)*core.BlockSize, []byte("w"))
	}
	for rounds = 0; rounds < 200; rounds++ {
		us, as := h.updates()
		for i, a := range as {
			if us[i].Off != 0 {
				h.answer(a, untaken)
			}
		}
		h.write(uint64(1_000_000+rounds), offIn(0)+uint64(waits+1)*core.BlockSize, []byte("f"))
		us, as = h.updates()
		went := false
		for i, a := range as {
			if us[i].Off == uint32(waits+1)*core.BlockSize {
				h.answer(a, Response{Kind: KindReply, Version: MakeVersion(1, 1)})
				went, fresh = true, fresh+1
			}
		}
		if !went {
			return rounds, fresh
		}
		h.at(h.ctx.Now + ClientRetryMax)
	}
	return rounds, fresh
}

// One write sent twice still holds its placement group's window. Refused writes that take an ID at each try use that window
// up: a flush stops after a few tries of them, where 4,096 writes of the mount's own had to pass before.
func TestRetriesOfWaitingWritesLeaveTheWindowToOthers(t *testing.T) {
	const waits = 200
	rounds, fresh := idsLeft(t, waits, clientPlants{})
	before, freshBefore := idsLeft(t, waits, clientPlants{keepUntaken: true})
	t.Logf("%d waiting: the group stops after %d rounds and %d other writes; with IDs kept after %d rounds, %d writes", waits, rounds, fresh, before, freshBefore)
	if rounds < before {
		t.Errorf("a flush stops after %d s of retries, though the mount sent %d other writes", rounds*int(ClientRetryMax/1_000_000), fresh)
	}
}
