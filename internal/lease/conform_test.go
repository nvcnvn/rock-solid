package lease

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// specUnit is the epoch model's unit of real time, 10 ms; a clock reading's unit is that times a rate in per mille, 10 µs.
const specUnit = 10_000

// specOffset is what a code reading adds to ten times the spec's reading of the same clock: the spec's clocks start at 0, and the grantor's run starts at reading 0, a whole lease before the trace, so its restart wait is over as the spec's Init has it.
const specOffset = 10_000_000

// specClocks are a node's clocks as the epoch model's Tick advances them: in 10 µs units, at rates in per mille, raw stopped
// while suspended or paused and CLOCK_BOOTTIME while paused.
type specClocks struct {
	raw, boot, rawR, bootR, sleptAt int64
	suspended, paused               bool
}

func (c *specClocks) tick() {
	if !c.suspended && !c.paused {
		c.raw += c.rawR
	}
	if !c.paused {
		c.boot += c.bootR
	}
}

func (c *specClocks) at() Time {
	return Time{Boot: core.Tick(10*c.boot + specOffset), Raw: core.Tick(10*c.raw + specOffset)}
}

// heldFlags is OutLeaseGrant's held: bit 0 a window open, bit 1 a lease.
func heldFlags(p *held) uint64 {
	f := uint64(0)
	if len(p.win) > 0 {
		f |= 1
	}
	if p.gave {
		f |= 2
	}
	return f
}

// leaseConformRun runs holder node 1 and grantor node 2 for 30 s in the epoch model's time: every step at a 10 ms instant,
// messages arriving as sent, the holder asking whenever Due says so and at most once an instant, the grantor heartbeating a
// heartbeat after its last grant or heartbeat once it has granted, as the model's loop timers do, and, at whole seconds, the
// holder suspended, woken with CLOCK_BOOTTIME up to 1 s short or, after 1 s, gaining nothing and delivering no Resumed,
// VM-paused or continued. The holder's raw clock runs 4% slow, exact or 4% fast and its CLOCK_BOOTTIME at real time, so
// that most rate bounds are no whole per mille; the grantor's raw clock 4% slow, exact or 4% fast, and its CLOCK_BOOTTIME at
// that rate or 22.6% off it. What the holder and grantor hold is recorded at each change and at every
// whole second, always a spec deadline, so a lease the code keeps past the spec's is compared there. It returns the run's records, and the first time the holder holds a lease
// its grantor no longer keeps while the holder runs.
func leaseConformRun(seed uint64, pl plants, hcfg Config) ([]trace.Record, error) {
	rng := core.NewRand(seed)
	gc := specClocks{rawR: []int64{960, 1000, 1040}[rng.Below(3)]}
	slew := []int64{-226, 0, 226}[rng.Below(3)]
	gc.bootR = gc.rawR * (1000 + slew) / 1000
	hc := specClocks{rawR: []int64{960, 1000, 1040}[rng.Below(3)]}
	hslew := (1_000_000+hc.rawR-1)/hc.rawR - 1000
	hc.bootR = hc.rawR * (1000 + hslew) / 1000
	holder, grantorID := core.NodeID{Node: 1}, core.NodeID{Node: 2}
	h, g := NewHolder(hcfg), NewGrantor(cfg, 1, Time{})
	h.plant, g.plant = pl, pl
	var recs []trace.Record
	var now int64
	rec := func(node uint32, name trace.Name, f ...uint64) {
		r := trace.Record{Tick: core.Tick(now * specUnit), Node: node, Sim: true, Name: name}
		copy(r.Fields[:], f)
		recs = append(recs, r)
	}
	rec(1, trace.OutLeaseRates, uint64(hc.rawR), uint64(1000+hslew))
	rec(2, trace.OutLeaseRates, uint64(gc.rawR), uint64(1000+slew))
	var queued bool
	var queuedRaw core.Tick
	lastHb := int64(-1)
	faults := 0
	id := core.RequestID(0)
	valid, live := false, false
	for ; now < 3000; now++ {
		if now > 0 {
			hc.tick()
			gc.tick()
		}
		if now%100 == 0 {
			valid, live = h.Valid(grantorID, hc.at()), g.Live(holder, gc.at())
			rec(1, trace.OutLeaseHeld, 2, b2u(valid), b2u(live))
		}
		if now > 0 && now%100 == 0 && faults < 4 {
			switch {
			case hc.suspended && rng.Chance(1, 2):
				hc.suspended = false
				slept := hc.boot - hc.sleptAt
				if slept <= 100*hc.bootR && rng.Chance(1, 2) {
					hc.boot = hc.sleptAt
					rec(1, trace.OutLeaseFault, 3, 0)
					break
				}
				cut := int64(0)
				if rng.Chance(1, 2) {
					cut = min(slept-1, 100_000)
				}
				hc.boot -= cut
				rec(1, trace.OutLeaseFault, 2, uint64(10*cut))
				h.Resumed()
			case hc.paused && rng.Chance(1, 2):
				hc.paused = false
				rec(1, trace.OutLeaseFault, 5, 0)
				h.Resumed()
			case !hc.suspended && !hc.paused && rng.Chance(1, 6):
				faults++
				hc.suspended, hc.sleptAt = true, hc.boot
				rec(1, trace.OutLeaseFault, 1, 0)
			case !hc.suspended && !hc.paused && rng.Chance(1, 6):
				faults++
				hc.paused = true
				rec(1, trace.OutLeaseFault, 4, 0)
			}
		}
		running := !hc.suspended && !hc.paused
		gt := gc.at()
		if queued && running {
			queued = false
			h.OnHeartbeat(grantorID, g.Run(), queuedRaw, hc.at())
			rec(1, trace.OutLeaseBeat, 2, 2, heldFlags(h.find(grantorID)))
		}
		if lastHb >= 0 && now >= lastHb+100 {
			lastHb = now
			if running {
				h.OnHeartbeat(grantorID, g.Run(), gt.Raw, hc.at())
				rec(2, trace.OutLeaseBeat, 1, 0, heldFlags(h.find(grantorID)))
			} else {
				queued, queuedRaw = true, gt.Raw
				rec(2, trace.OutLeaseBeat, 1, 1, 0)
			}
		}
		if running && h.Due(grantorID, hc.at()) {
			id++
			h.Ask(grantorID, id, hc.at())
			sup, ok := g.Grant(holder, 1, 1, gt)
			if !ok {
				return recs, fmt.Errorf("at %d ms the grantor refused", now*10)
			}
			lastHb = now
			h.OnGrant(grantorID, Grant{ID: id, Run: g.Run(), Raw: gt.Raw, Support: sup}, hc.at())
			p := h.find(grantorID)
			rec(1, trace.OutLeaseGrant, 2, p.support, p.bound, p.am, heldFlags(p))
		}
		v, l := h.Valid(grantorID, hc.at()), g.Live(holder, gt)
		if v != valid || l != live {
			valid, live = v, l
			rec(1, trace.OutLeaseHeld, 2, b2u(v), b2u(l))
		}
		if running && v && !l {
			return recs, fmt.Errorf("at %d ms the holder holds a lease its grantor no longer keeps", now*10)
		}
	}
	return recs, nil
}

func b2u(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// writeLeaseTrace keeps a run's records for scripts/conform.sh as name.trace.
func writeLeaseTrace(t *testing.T, name string, recs []trace.Record) {
	t.Helper()
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	var b []byte
	for i := range recs {
		b = append(recs[i].Append(b), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, name+".trace"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The lease conformance run keeps every lease within its grant; with CONFORM_DIR set it leaves each seed's trace for the
// epoch model's lease trace spec, models/epoch/trace_lease.tla.
func TestConformLease(t *testing.T) {
	seeds.Run(t, 0, 10, func(seed uint64) {
		recs, err := leaseConformRun(seed, plants{}, cfg)
		writeLeaseTrace(t, fmt.Sprintf("lease-%d", seed), recs)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// leaseConformPlants are the holder's and grantor's plants the lease traces are run under, each the epoch model's
// counterexample of its negative configuration.
var leaseConformPlants = map[string]plants{
	"slowerClock":      {slowerClock: true},
	"fasterClock":      {fasterClock: true},
	"beforeBound":      {beforeBound: true},
	"widenLate":        {widenLate: true},
	"marginExact":      {marginExact: true},
	"noResumedEnd":     {noResumedEnd: true},
	"noStepCheck":      {noStepCheck: true},
	"stepOnGrantsOnly": {stepOnGrantsOnly: true},
	"halfStep":         {halfStep: true},
	"checkBeforeBound": {checkBeforeBound: true},
}

// With CONFORM_DIR set, each plant's lease trace over the seeds, and noResumeMargin's, a holder with Resume 0
// (neg-no-resume-margin), for scripts/conform.sh plants to check against its unplanted baseline.
func TestLeasePlantsKeepTraces(t *testing.T) {
	if os.Getenv("CONFORM_DIR") == "" {
		t.Skip("CONFORM_DIR not set")
	}
	seeds.Run(t, 0, 10, func(seed uint64) {
		for name, pl := range leaseConformPlants {
			recs, _ := leaseConformRun(seed, pl, cfg)
			writeLeaseTrace(t, fmt.Sprintf("lease-plant-%s-%d", name, seed), recs)
		}
		noResume := cfg
		noResume.Resume = 0
		recs, _ := leaseConformRun(seed, plants{}, noResume)
		writeLeaseTrace(t, fmt.Sprintf("lease-plant-noResumeMargin-%d", seed), recs)
	})
}
