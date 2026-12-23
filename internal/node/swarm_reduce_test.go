package node

import (
	"flag"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/metamorphic"
)

var swarmReduce = flag.Bool("swarm.reduce", false, "drop faults from a failing swarm run's plan while it fails the same way, and print what is left")

// failureKind is err without its numbers, as far as the first words tell one failure from another.
func failureKind(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, err.Error())
	return s[:min(len(s), 80)]
}

// reduceSwarm is the smallest plan it finds that still fails seed's run as err: without a fault the later
// ones meet another schedule, so a rare failure may keep faults it does not need.
func reduceSwarm(t testing.TB, seed uint64, plant func(w *swarmRun), err error) *swarmDraw {
	d := drawSwarm(seed)
	d.plan = metamorphic.Reduce(d.plan, func(plan []fault) bool {
		c := d
		c.plan = plan
		return failureKind(newSwarmRun(t, seed, c, plant).run()) == failureKind(err)
	})
	return &d
}
