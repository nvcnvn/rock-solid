package chunkstore

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// tapesOff has the runs record on no tape, so a test can compare a run with and without one.
var tapesOff bool

// abRun fails t if run f, which prints what its schedule decided, prints otherwise on a tape.
func abRun(t *testing.T, f func() string) {
	t.Helper()
	tapesOff = true
	off := f()
	tapesOff = false
	on := f()
	if on != off {
		t.Errorf("tape changes the run: off %s, on %s", off, on)
	}
}

// A tape only records: the primary-change and rot runs take the same schedule with it as without it.
func TestTapeKeepsPrimarySchedules(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 4, 5, 6, 7, 8, 12, 15, 67, 194} {
		for _, real := range []bool{false, true} {
			abRun(t, func() string {
				r, err := runPrimaryRunOn(t, seed, nil, real, 2, real, false, true, nil)
				return fmt.Sprintf("seed %d real %v err %v trace %x steps %d", seed, real, err != nil, sha256.Sum256(r.c.s.Trace()), r.c.s.Steps())
			})
		}
	}
}

// A tape only records: the rot run takes the same schedule with it as without it.
func TestTapeKeepsRotSchedules(t *testing.T) {
	for _, seed := range []uint64{0, 1, 2, 3, 110, 1915, 5634} {
		abRun(t, func() string {
			r, err := runPrimaryRunOn(t, seed, nil, false, 2, false, false, true, &rotRun{rng: core.NewRand(seed ^ 0x707)})
			return fmt.Sprintf("seed %d err %v trace %x", seed, err != nil, sha256.Sum256(r.c.s.Trace()))
		})
	}
}
