package node

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	swarmMounts = 2
	swarmProcs  = 3
	// swarmClient is the client-only node, after the purge run's.
	swarmClient = 8
	// swarmFor is how long the faults last, and pairWithin how soon after a fault a second may follow it.
	swarmFor   core.Tick = 60_000_000
	pairWithin core.Tick = 3_000_000
	// longestShort is the longest a killed daemon is away that comes back within its lease.
	longestShort core.Tick = 3_000_000
)

// swarmDraw is what a seed draws before its run starts: the faults and jobs that are on, each with
// chance 1/2, each process's job, the cluster's and the mounts' settings and the plan.
type swarmDraw struct {
	// skipped are the open bugs whose ingredient the draw left out.
	skipped []int
	faults  [swarmFaults]bool
	jobs    [swarmMounts * swarmProcs]int
	every   core.Tick
	disk    runDisk
	// devs is how many disks each storage node has.
	devs []int
	// writeBack is what each mount may buffer, 0 for none.
	writeBack int
	plan      []fault
}

// swarmJitters are how late a message may be in a run: with none, calls that take the same steps keep in step,
// and one node's calls seldom overtake each other.
var swarmJitters = [...]core.Tick{0, 500, 5_000}

// swarmDevs are the disks a run's three storage nodes may have, and swarmBlocks a disk's size, runBlocks being the least a log scaled to its disk fits.
var (
	swarmDevs   = [...][]int{{1, 2, 1}, {1, 1, 1}, {2, 2, 2}}
	swarmBlocks = [...]uint64{runBlocks, 2 * runBlocks, 8 * runBlocks}
)

// swarmSlow are the messages a run has come late, past the calls another connection carries meanwhile.
var swarmSlow = [...]slowNet{{}, {in: 8, by: 10_000}, {in: 8, by: 50_000}}

func drawSwarm(seed uint64) swarmDraw {
	rng := core.NewRand(seed ^ 0x5a4b)
	var d swarmDraw
	var kinds, jobs []int
	if !rng.Chance(1, 8) {
		kinds = drawOn(rng, swarmFaults)
	}
	jobs = drawOn(rng, swarmJobs)
	d.disk = runDisk{replicas: 2 + int(rng.Below(2)), writeLimit: []uint8{0, 15}[rng.Below(2)], replay: []uint64{0, 4 << 20}[rng.Below(2)]}
	d.disk.jitter = swarmJitters[rng.Below(uint64(len(swarmJitters)))]
	d.disk.slow = swarmSlow[rng.Below(uint64(len(swarmSlow)))]
	d.devs = swarmDevs[rng.Below(uint64(len(swarmDevs)))]
	d.disk.step = []uint64{0, 1 << 20, 16 << 20}[rng.Below(3)]
	if d.disk.cleanFree = []int{0, -1, 2}[rng.Below(3)]; d.disk.cleanFree < 0 && !*swarmOpen {
		d.disk.cleanFree, d.skipped = 1, append(d.skipped, 635)
	}
	for i := range d.disk.blocks {
		for k := range d.disk.blocks[i] {
			d.disk.blocks[i][k] = swarmBlocks[rng.Below(uint64(len(swarmBlocks)))]
		}
	}
	if rng.Chance(3, 4) {
		d.writeBack = swarmWriteBack
	}
	for i := range d.jobs {
		d.jobs[i] = jobs[rng.Below(uint64(len(jobs)))]
	}
	if slices.Contains(jobs, jobHand) {
		d.handOn(int(rng.Below(swarmMounts)), slices.DeleteFunc(jobs, func(j int) bool { return j == jobHand }), rng)
	}
	// Only an even slot's process writes a commit file.
	if i := slices.Index(d.jobs[:], jobSync); i%2 == 1 {
		d.jobs[i-1], d.jobs[i] = d.jobs[i], d.jobs[i-1]
	}
	for _, k := range kinds {
		d.faults[k] = true
	}
	d.every = []core.Tick{15_000_000, 5_000_000}[rng.Below(2)]
	for at := core.Tick(rng.Below(uint64(d.every))); len(kinds) > 0 && at < swarmFor; at += core.Tick(rng.Range(1, 2*uint64(d.every))) {
		k := int(rng.Below(uint64(len(kinds))))
		d.plan = append(d.plan, drawFault(rng, kinds[k], at))
		if rng.Chance(1, 2) {
			if len(kinds) > 1 {
				k = (k + 1 + int(rng.Below(uint64(len(kinds)-1)))) % len(kinds)
			}
			at += core.Tick(rng.Below(uint64(pairWithin)))
			d.plan = append(d.plan, drawFault(rng, kinds[k], at))
		}
	}
	if d.meets637() && !*swarmOpen {
		d.disk.writeLimit, d.skipped = 0, append(d.skipped, 637)
	}
	return d
}

// handOn has two processes of mount pair and one of the other do the hand-on job, and the rest draw of jobs, or do it too if there is none.
func (d *swarmDraw) handOn(pair int, jobs []int, rng *core.Rand) {
	for i := range d.jobs {
		if in := i % swarmProcs; in == 0 || in == 1 && i/swarmProcs == pair || len(jobs) == 0 {
			d.jobs[i] = jobHand
		} else if d.jobs[i] == jobHand {
			d.jobs[i] = jobs[rng.Below(uint64(len(jobs)))]
		}
	}
}

// drawOn is each of n kinds with chance 1/2, and one of them if none came.
func drawOn(rng *core.Rand, n int) []int {
	var on []int
	for i := range n {
		if rng.Chance(1, 2) {
			on = append(on, i)
		}
	}
	if len(on) == 0 {
		on = append(on, int(rng.Below(uint64(n))))
	}
	return on
}

func (d *swarmDraw) String() string {
	var b strings.Builder
	b.WriteString("faults:")
	for k, on := range d.faults {
		if on {
			b.WriteString(" " + faultNames[k] + ",")
		}
	}
	fmt.Fprintf(&b, " one every %d s; %d copies, write_limit %d, replay window %d, merge step %d, clean_free %d, disks %v of %v blocks, write-back %d, messages up to %d us late, slow %+v; jobs:", d.every/1_000_000, d.disk.replicas, d.disk.writeLimit, d.disk.replay, d.disk.step, d.disk.cleanFree, d.devs, d.disk.blocks, d.writeBack, d.disk.jitter, d.disk.slow)
	for _, j := range d.jobs {
		b.WriteString(" " + jobNamesOf[j])
	}
	for _, f := range d.plan {
		b.WriteString("\n  " + f.String())
	}
	return b.String()
}
