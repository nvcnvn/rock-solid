package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The flicker run writes to a 3-copy pool whose flicker_limit is 3 while one drive, a disk of node 5 and at some seeds a voter's
// too, hangs again and again, at first among reboots, a rolling restart of every node as an upgrade makes, voter crashes and cuts.
// What holds: no other disk ever has a flicker counted; the drive ends out of use, or damped with no PG on it, and then its hangs stop no PG's writes
// and its node's reboot does not bring it back; and every PG reads back its last acknowledged write.
const (
	flickerLimit  = 3
	flickerRounds = 6
	// flickerPause is a PG's pause between writes, and flickerGap the longest between two acknowledged ones once the drive is out.
	flickerPause = 250_000
	flickerGap   = 1_000_000
)

// setFlickerLimit sets the pool's limit on each leader in turn until one commits it.
func (r *nodesRun) setFlickerLimit(limit uint8) error {
	asked := -1
	if !r.until(setupWithin, func() bool {
		l := r.leader()
		if l < 0 {
			return false
		}
		c := r.vs[l].h.Control()
		if l != asked {
			asked = l
			if err := c.SetPool(runPool, chunkstore.PoolSpec{FlickerLimit: &limit}, c.AppendDisks(nil)); err != nil {
				r.t.Fatal(err)
			}
		}
		return len(c.Pools()) == 1 && c.Pools()[0].Pool.FlickerLimit == limit
	}) {
		return fmt.Errorf("flicker_limit %d never committed", limit)
	}
	return nil
}

func runFlicker(t *testing.T, seed uint64) error {
	r, w := newFlapRun(t, seed)
	w.pause = flickerPause
	if err := r.setFlickerLimit(flickerLimit); err != nil {
		return err
	}
	const drive = uint32(firstStore + 1)
	var id uint32
	rng := core.NewRand(seed ^ 0xf11c)
	draw := func(from, to core.Tick) core.Tick { return core.Tick(rng.Range(uint64(from), uint64(to))) }
	shared := -1
	if rng.Chance(1, 3) {
		shared = int(rng.Below(3))
	}
	var bad error
	var out, up, damped bool
	members := func() (n int) {
		for i := range w.table.Pools[0].PGs {
			for _, m := range w.table.Pools[0].PGs[i].Members {
				if m.Disk == id {
					n++
				}
			}
		}
		return n
	}
	look := func() {
		w.step()
		l := r.leader()
		if l < 0 {
			return
		}
		r.vs[l].h.Control().EachDisk(func(d metaDisk) {
			if d.Node == drive && d.Device&0xff == 0 {
				id, out, up = d.ID, d.Out, d.Up
				st, _ := r.vs[l].h.Control().Detector().Down(id)
				damped = st.Damped
			} else if (d.Out || len(d.Flickers) > 0) && bad == nil {
				bad = fmt.Errorf("at %d healthy disk %d is counted as flickering: %+v", r.s.Time(), d.ID, d)
			}
		})
	}
	run := func(d core.Tick) {
		for end := r.s.Time() + d; r.s.Time() < end && !r.stopped(); {
			r.step()
			look()
		}
	}
	hang := func(on bool) {
		r.s.Node(drive).Disk(0).Hang(on)
		if shared >= 0 {
			r.s.Node(uint32(shared) + firstVoter).Disk(0).Hang(on)
		}
	}
	flick := func() {
		hang(true)
		run(draw(1_500_000, 4_000_000))
		hang(false)
	}
	failed := func() error {
		if r.stopped() {
			return r.inv.Check()
		}
		if bad != nil {
			return bad
		}
		return w.lost
	}
	never := r.s.Time() + 1<<40
	for range flickerRounds {
		flick()
		run(draw(500_000, 3_000_000))
		switch rng.Below(5) {
		case 0:
			r.crash(uint32(firstStore+rng.Below(uint64(len(devicesOn)))), draw(300_000, 12_000_000), never)
		case 1:
			for id := uint32(firstStore + len(devicesOn) - 1); id >= firstVoter; id-- {
				r.crash(id, draw(300_000, 2_000_000), never)
				run(draw(3_000_000, 5_000_000))
			}
		case 2:
			if l := r.leader(); l >= 0 {
				r.crash(uint32(l)+firstVoter, draw(300_000, 6_000_000), never)
			}
		case 3:
			a, b := firstVoter+uint32(rng.Below(3)), uint32(firstStore+rng.Below(uint64(len(devicesOn))))
			r.s.Partition(a, b, false)
			r.cuts = append(r.cuts, cut{a, b, r.s.Time() + draw(500_000, 12_000_000)})
		}
		run(draw(5_000_000, 15_000_000))
	}
	run(15_000_000)
	// A flicker while a PG needs the drive does not take it out, the next one does. Flap damping may hold it down till then, so long that its
	// members refill elsewhere, and each hang starts that wait again. One down for slow_disk_window alone comes back and is given PGs again.
	for k := 0; !out && !(damped && members() == 0); k++ {
		for end := r.s.Time() + chunkstore.FlapWindow + chunkstore.SlowDiskWindow; !up && r.s.Time() < end; {
			run(1_000_000)
		}
		if k == 2*flickerLimit || !up || failed() != nil {
			return errors.Join(fmt.Errorf("the drive is not out after %d hangs, up %v", flickerRounds+k, up), failed())
		}
		flick()
		run(draw(8_000_000, 12_000_000))
	}
	t.Logf("seed %d: shared with voter %d, out %v at %d after %d terms", seed, shared+1, out, r.s.Time(), r.vs[r.leader()].h.Shard().Raft().Term())
	run(10_000_000)
	for i := range w.pgs {
		w.pgs[i].okAt, w.pgs[i].long = r.s.Time(), 0
	}
	for range 2 {
		flick()
		run(draw(5_000_000, 8_000_000))
	}
	for i := range w.pgs {
		if p := &w.pgs[i]; max(p.long, r.s.Time()-p.okAt) > flickerGap {
			return fmt.Errorf("with the drive out, its hangs stop PG %d's writes for %d ms", i, max(p.long, r.s.Time()-p.okAt)/1000)
		}
	}
	r.crash(drive, draw(300_000, 9_000_000), never)
	run(30_000_000)
	if !out && members() > 0 {
		return fmt.Errorf("its node's reboot brought the drive back")
	}
	w.quiet = true
	settle := func() bool {
		return r.until(setupWithin, func() bool { look(); return w.idle() })
	}
	if !settle() {
		return fmt.Errorf("writes still out: %+v, %v", w.pgs, failed())
	}
	if w.check(); !settle() {
		return fmt.Errorf("reads still out: %+v, %v", w.pgs, failed())
	}
	if err := failed(); err != nil {
		return err
	}
	return r.settle()
}

func TestADriveThatKeepsFlickeringEndsOutAndLosesNoWrite(t *testing.T) {
	seeds.Run(t, 0, 1, func(seed uint64) {
		if err := runFlicker(t, seed); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
