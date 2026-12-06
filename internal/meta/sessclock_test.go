package meta

import (
	"math/rand/v2"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// runClocks is whether a simulated run draws clock faults. A seed pinned for a bug it once found
// replays on the steady clocks it was found with: clock faults move every seed's schedule.
type runClocks bool

const (
	steadyClocks runClocks = false
	slewedClocks runClocks = true
)

func (c runClocks) settings() sim.Settings {
	set := sim.DefaultSettings()
	if c {
		set.ClockNum, set.ClockDen = 1, 2000
	}
	return set
}

// steadySessionSeeds are the session run's seeds pinned for a bug they found before the run
// slewed its clocks, which they replay without the slew.
var steadySessionSeeds = map[uint64]bool{26788: true}

// sessClock is a node's two clocks in the session run: from each segment's real time on, they read
// its readings plus the real time since times its rates.
type sessClock struct{ segs []clockSeg }

type clockSeg struct {
	from, boot, raw core.Tick
	bootPPM, rawPPM uint64
}

func (c *sessClock) at(t core.Tick) lease.Time {
	i := len(c.segs) - 1
	for c.segs[i].from > t {
		i--
	}
	s := &c.segs[i]
	d := uint64(t - s.from)
	return lease.Time{Boot: s.boot + core.Tick(d*s.bootPPM/lease.PPM), Raw: s.raw + core.Tick(d*s.rawPPM/lease.PPM)}
}

// set runs the clocks at new rates from real time t on, 0 for stood still.
func (c *sessClock) set(t core.Tick, bootPPM, rawPPM uint64) {
	lt := c.at(t)
	c.segs = append(c.segs, clockSeg{from: t, boot: lt.Boot, raw: lt.Raw, bootPPM: bootPPM, rawPPM: rawPPM})
}

func (c *sessClock) rates() (uint64, uint64) { s := c.segs[len(c.segs)-1]; return s.bootPPM, s.rawPPM }

// reslew sets, from real time t on, a new slew of CLOCK_BOOTTIME from the raw clock drawn from
// rng: none, chrony's 8.33% either way, or any up to 22.6%; a nil clock only draws.
func (c *sessClock) reslew(t core.Tick, rng *rand.Rand) {
	slew := [...]int64{0, 83_333, -83_333, rng.Int64N(452_001) - 226_000}[rng.IntN(4)]
	if c != nil {
		_, raw := c.rates()
		c.set(t, uint64(int64(raw)+int64(raw)*slew/lease.PPM), raw)
	}
}
