package node

import (
	"os"
	"strconv"
	"testing"
)

func searchPlant(r *nodesRun, name string) {
	switch name {
	case "voteEveryone":
		r.planted = func() {
			for _, v := range r.vs {
				if v.h != nil {
					v.h.Shard().Raft().PlantVoteEveryone()
				}
			}
		}
	case "freshGrantNoCheck":
		r.planted = func() {
			for _, sr := range r.ns {
				for _, dm := range sr.dms {
					if d := dm.dl.D; d != nil && d.Replica() != nil {
						d.Replica().PlantFreshGrantNoCheck()
					}
				}
			}
		}
	case "evictAtOnce", "ackReachableOnly":
		r.planted = func() {
			for _, v := range r.vs {
				if v.h != nil && v.h.Control() != nil {
					if name == "evictAtOnce" {
						v.h.Control().PlantEvictAtOnce()
					} else {
						v.h.Control().PlantAckReachableOnly()
					}
				}
			}
		}
	}
}

func TestZZPlantSearch(t *testing.T) {
	name := os.Getenv("PLANT")
	from, _ := strconv.Atoi(os.Getenv("FROM"))
	n, _ := strconv.Atoi(os.Getenv("N"))
	for seed := uint64(from); seed < uint64(from+n); seed++ {
		r, a := newAuditRun(t, seed, loopPlants{})
		searchPlant(r, name)
		err := r.run()
		t.Logf("RESULT %s seed %d: confirmed %v; run err %v", name, seed, a.confirmed, err != nil)
	}
}
