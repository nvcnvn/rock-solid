package chunkstore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Disk 1 ordered the old punch, disk 2 logged it, disk 3 lacks it and is away. Both heard of the restore, and their records are durable. Then nodes
// crash and come back in any order, the group's primary and marks change at each step, and a client writes block 1 whenever the group serves. Once all are back
// the group must serve, block 0 keep its bytes on every disk, and block 1 hold the last acknowledged write or one sent after it.
func TestNoOrderOfFailuresAfterAHeardRestoreFreesTheChunk(t *testing.T) {
	t.Parallel()
	waits := 0
	seeds.Run(t, 1, 40, func(seed uint64) {
		held, err := failAfterARestore(t, seed, false)
		waits += held
		if err != nil {
			t.Error(err)
		}
	})
	if seeds.Default() && waits == 0 {
		t.Error("no peering waited for a disk that can say whether the punch was answered")
	}
}

// Planted, a group decides without the disk that can say, and some order of failures frees the chunk.
func TestAnOrderOfFailuresAfterAHeardRestoreFreesTheChunkUnheld(t *testing.T) {
	if !seeds.Catch(t, nil, 1, seeds.For(29, 200), func(seed uint64) (bool, error) {
		_, err := failAfterARestore(t, seed, true)
		return err != nil, nil
	}) {
		t.Error("no order freed the chunk")
	}
}

// failAfterARestore is one seed's run, with the number of times it saw the group wait.
func failAfterARestore(t *testing.T, seed uint64, unheld bool) (waits int, err error) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 7))
	minLive := uint8(1 + rng.IntN(2))
	c, ch, _ := orderedBefore(t, 3, minLive, PurgerSession(3), SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, false, func(r *Replica) { r.plant.stoodUnheld = unheld })
	c.runFor(100_000)
	var trail, wrong []string
	note := func(f string, a ...any) { trail = append(trail, fmt.Sprintf(f, a...)) }
	up := [3]bool{true, true, false}
	type wrote struct {
		id   core.RequestID
		fill byte
	}
	var ws []wrote
	away := c.s.Time() + awayFor
	start := func(d int) {
		if d == 2 && c.s.Time() < away {
			c.runFor(away - c.s.Time())
		}
		if !c.s.Node(uint32(d)).Up() {
			c.s.Restart(uint32(d))
		}
		c.reps[d].plant.stoodUnheld = unheld
		up[d] = true
	}
	hear := func() {
		for d := range 3 {
			if c.s.Node(uint32(d)).Up() {
				c.setSessions(c.sessions, d)
			}
		}
	}
	table := func(lagging bool) {
		lead := uint32(1 + rng.IntN(3))
		c.handOver(func(t *Table) {
			ledBy(lead)(t)
			for d := range 3 {
				_, e := t.entry(pg0)
				m := MarkUp
				if !up[d] && !lagging {
					m = MarkDown
				}
				for i := range e.Members {
					if e.Members[i].Disk == uint32(d+1) {
						e.Members[i].Mark = m
					}
				}
			}
		})
		note("table led by %d lagging %v up %v active %v", lead, lagging, up, c.active())
	}
	for range 3 + rng.IntN(6) {
		d := rng.IntN(3)
		switch k := rng.IntN(3); {
		case up[d] && k > 0:
			c.s.CrashRandom(uint32(d))
			up[d] = false
			note("crash %d", d+1)
		case !up[d]:
			start(d)
			note("start %d", d+1)
		}
		c.runFor(core.Tick(rng.IntN(1_000_000)))
		hear()
		if up[0] || up[1] || up[2] {
			table(rng.IntN(4) == 0)
		}
		if _, e := c.table.entry(pg0); true {
			if p := c.primary(pg0); p >= 0 && up[p] {
				if len(c.reps[p].PeeringHeld(pg0, e.Interval)) > 0 {
					waits++
				}
				if c.active() && rng.IntN(3) > 0 {
					f := byte(0x40 + len(ws))
					id := c.write(pg0, ch, core.BlockSize, append([]byte{f}, make([]byte, core.BlockSize-1)...))
					ws = append(ws, wrote{id, f})
					c.runFor(core.Tick(rng.IntN(3_000_000)))
					rp, ok := c.cl.replies[id]
					note("write %#x answered %v %v", f, ok, rp.Status)
				}
			}
		}
	}
	for d := range 3 {
		start(d)
	}
	c.runFor(1_000_000)
	for range 3 {
		hear()
		table(false)
	}
	c.runFor(30_000_000)
	bad := func(f string, a ...any) { wrong = append(wrong, fmt.Sprintf(f, a...)) }
	if !c.active() {
		_, e := c.table.entry(pg0)
		bad("the group does not serve with all back, held for %v", c.reps[c.primary(pg0)].PeeringHeld(pg0, e.Interval))
	}
	acked := -1
	for i, w := range ws {
		if rp, ok := c.cl.replies[w.id]; ok && rp.Status == StatusOK {
			acked = i
		}
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 0); got[0] != 0x11 {
			bad("disk %d block 0 holds %#x", d+1, got[0])
		}
		got, ok := c.diskBlock(d, ch, 1)[0], acked < 0
		for i := max(acked, 0); i < len(ws); i++ {
			ok = ok || ws[i].fill == got
		}
		if !ok {
			bad("disk %d block 1 holds %#x, last acknowledged %#x", d+1, got, ws[acked].fill)
		}
	}
	if len(wrong) > 0 {
		return waits, fmt.Errorf("seed %d: %s\n%s", seed, strings.Join(wrong, "; "), strings.Join(trail, "\n"))
	}
	return waits, nil
}
