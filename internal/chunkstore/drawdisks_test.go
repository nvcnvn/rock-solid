package chunkstore

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// slowOdds is the odds against a fault run's seed drawing a slow disk.
const slowOdds = 3

// drawSlow slows the disk of one of a run's nodes, in one seed of slowOdds, 2 to 100 times for the
// whole run, never failing, from a source of its own so a seed that draws none keeps its schedule.
// The seeds pinned for a bug they found (0, 22192, 29984, 62002) draw none.
func drawSlow(seed uint64, s *sim.Scheduler, nodes int) {
	rng := core.NewRand(seed ^ 0x5108)
	if rng.Chance(1, slowOdds) {
		s.Node(uint32(rng.Below(uint64(nodes)))).Disk(0).SetSlow(rng.Range(2, 100))
	}
}
