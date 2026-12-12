package fsclient

import (
	"fmt"
	"testing"
)

// lockTapeOff has the lock run record on no tape.
var lockTapeOff bool

// A tape only records: the lock run takes the same schedule with it as without it.
func TestTapeKeepsLockSchedules(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 173, 413, 834, 1650, 2851, 24407, 343, 617, 1215} {
		run := func() string {
			r := newMixedLockRun(t, seed)
			err := r.runLocks()
			return fmt.Sprintf("seed %d err %v steps %d g %d b %d f %d d %d fe %d rs %d i %d c %d keys %+v", seed, err != nil, r.steps, r.grants, r.blocked, r.flocks, r.deadlocks, r.fences, r.restarts, r.interrupts, r.crashes, lockKeys(r.nodes[0].h, r.ino))
		}
		lockTapeOff = true
		off := run()
		lockTapeOff = false
		if on := run(); on != off {
			t.Errorf("tape changes the run: off %s, on %s", off, on)
		}
	}
}
