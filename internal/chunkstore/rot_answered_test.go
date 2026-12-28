package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The primary-change run with one node restarting again and again past a record it lost, between its answer to a peering
// and the decision, or in an active interval: what it answered is no longer true, and the interval's list and writes
// reach it as it is back.
func TestAMemberRestartingPastALostRecordLosesNoWrite(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runRotAnswered(t, seed, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

func runRotAnswered(t *testing.T, seed uint64, plant *peerPlant) error {
	rr := &rotRun{rng: core.NewRand(seed ^ 0x707), answers: true}
	if plant == nil {
		rr.tears = core.NewRand(seed ^ 0x576)
	}
	_, err := runPrimaryRunOn(t, seed, plant, false, 2, false, false, true, rr)
	return err
}
