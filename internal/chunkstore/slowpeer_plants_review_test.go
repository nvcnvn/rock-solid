package chunkstore

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestReviewPlantCatches counts the seeds of REVIEW_FIRST to REVIEW_FIRST+REVIEW_N-1 that catch the plant REVIEW_PLANT.
func TestReviewPlantCatches(t *testing.T) {
	fault := func(standIn bool, inv string, set func(*rcluster)) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) {
			_, err := runFaultsOn(t, seed, 2, 24, &faultPlant{inv, set}, false, !standIn, true)
			return breaks(err, inv)
		}
	}
	oracle := func(inv string, minLive int, set func(*primaryRun)) func(uint64) (bool, error) {
		return func(seed uint64) (bool, error) {
			_, err := runPrimaryRunAt(t, seed, &peerPlant{inv, set}, false, minLive)
			return breaks(err, inv)
		}
	}
	plants := map[string]func(seed uint64) (bool, error){
		"clearNoSource":     oracle(invKeptWritten, 2, func(r *primaryRun) { r.c.replicaPlants.clearNoSource = true }),
		"mergeOnDropped":    oracle(invKeptWritten, 2, func(r *primaryRun) { r.c.replicaPlants.mergeOnDropped, r.c.replicaPlants.listerOrders = true, true }),
		"editKeepsInterval": oracle(invOneVersion, 2, func(r *primaryRun) { r.a.plant.editKeepsInterval = true }),
		"peerInOldInterval": oracle(invOneVersion, 1, func(r *primaryRun) { r.c.replicaPlants.peerInOldInterval = true }),
		"leftNeverSettles": func(seed uint64) (bool, error) {
			_, err := runPrimaryRun(t, seed, &peerPlant{invLeftGated, func(r *primaryRun) { r.c.replicaPlants.leftNeverSettles = true }}, true)
			return err != nil && strings.Contains(err.Error(), invLeftGated), nil
		},
		"fenceOnArrival": func(seed uint64) (bool, error) {
			return breaks(runReadsWith(t, seed, true, &readPlant{inv: invFencedWrite, set: func(r *readRun) { r.d.replicaPlants.fenceOnArrival = true }}), invFencedWrite)
		},
		"memberNoAsk":    fault(true, invRecovered, func(c *rcluster) { c.replicaPlants.memberNoAsk = true }),
		"activateEarly":  fault(false, invMappedAnswers, func(c *rcluster) { c.replicaPlants.activateEarly = true }),
		"writeOnUnfound": fault(false, invHeldOrdered, func(c *rcluster) { c.replicaPlants.writeOnUnfound = true }),
		"freedKnownDown": func(seed uint64) (bool, error) {
			l, err := runSweepKill(t, seed, plants{})
			return err == nil && l.zeros > 0, err
		},
		"peeringFillsDisk": func(seed uint64) (bool, error) {
			pr, err := runPrimaryRun(t, seed, nil, false)
			return err == nil && pr.fill != nil && filled(pr.c), err
		},
	}
	name := os.Getenv("REVIEW_PLANT")
	if name == "" {
		t.Skip("REVIEW_PLANT names no plant")
	}
	n, first := reviewInt("REVIEW_N", 300), reviewInt("REVIEW_FIRST", 0)
	var caught []int
	other := 0
	for s := first; s < first+n; s++ {
		ok, err := plants[name](uint64(s))
		if ok {
			caught = append(caught, s)
		} else if err != nil {
			other++
			fmt.Printf("%s seed %d: %.200v\n", name, s, err)
		}
	}
	fmt.Printf("COUNT %s: %d of %d seeds from %d, first %v, other errors %d\n", name, len(caught), n, first, caught[:min(6, len(caught))], other)
}
