package node

import (
	"slices"
	"testing"
)

// Over a night's worth of seeds, drawSwarm draws each fault kind and job on and off, a run with no fault, every
// ordered pair of fault kinds within pairWithin, and each value of each setting.
func TestTheSwarmRunDrawsEveryFeature(t *testing.T) {
	var on, off, jobs [max(swarmFaults, swarmJobs)]int
	var pairs [swarmFaults][swarmFaults]int
	quiet, aimed, planned, settings := 0, 0, 0, map[string]int{}
	for seed := range uint64(2000) {
		d := drawSwarm(seed)
		for k, is := range d.faults {
			if is {
				on[k]++
			} else {
				off[k]++
			}
		}
		for _, j := range d.jobs {
			jobs[j]++
		}
		if slices.Contains(d.jobs[:], jobSync) && d.jobs[0] != jobSync && d.jobs[2] != jobSync && d.jobs[4] != jobSync {
			t.Fatalf("seed %d has the commit job and no writer: %v", seed, d.jobs)
		}
		if slices.Contains(d.jobs[:], jobHand) {
			var on [swarmMounts]int
			for i, j := range d.jobs {
				if j == jobHand {
					on[i/swarmProcs]++
				}
			}
			if min(on[0], on[1]) < 1 || max(on[0], on[1]) < 2 {
				t.Fatalf("seed %d has the hand-on job without two processes of a mount and one of the other: %v", seed, d.jobs)
			}
		}
		if len(d.plan) == 0 {
			quiet++
		}
		for i, f := range d.plan {
			if !d.faults[f.kind] {
				t.Fatalf("seed %d plans %v, a kind it draws off", seed, f)
			}
			if planned++; f.aimed {
				aimed++
			}
			if i > 0 && f.at < d.plan[i-1].at+pairWithin {
				pairs[d.plan[i-1].kind][f.kind]++
			}
		}
		for name, first := range map[string]bool{
			"replicas": d.disk.replicas == 2, "write_limit": d.disk.writeLimit == 0, "replay window": d.disk.replay == 0,
			"write-back": d.writeBack == 0, "merge step": d.disk.step == 0, "clean_free": d.disk.cleanFree == 0, "disks": d.devs[1] == 2 && d.devs[0] == 1, "disk size": d.disk.blocks[0][0] == runBlocks, "jitter": d.disk.jitter == 0, "slow messages": d.disk.slow == slowNet{}, "every": d.every == 5_000_000,
		} {
			if first {
				settings[name]++
			}
		}
	}
	for k, name := range faultNames {
		if on[k] < 500 || off[k] < 500 {
			t.Errorf("%s is on in %d seeds and off in %d", name, on[k], off[k])
		}
		for j, n := range pairs[k] {
			if n < 20 {
				t.Errorf("%s then %s within 3 s comes %d times", name, faultNames[j], n)
			}
		}
	}
	for j, name := range jobNamesOf {
		if jobs[j] < 1000 {
			t.Errorf("%d processes do the job %s", jobs[j], name)
		}
	}
	for name, n := range settings {
		if n < 300 || n > 1700 {
			t.Errorf("%s has its first value in %d of 2000 seeds", name, n)
		}
	}
	if quiet < 100 || aimed*4 < planned*2 {
		t.Errorf("%d seeds have no fault, and %d of %d faults are aimed", quiet, aimed, planned)
	}
}
