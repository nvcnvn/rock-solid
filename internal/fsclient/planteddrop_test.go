package fsclient

import (
	"strings"
	"testing"
)

// Planted, a successor that drops every adopted file at its take, a host that never slept too,
// fails EIO the read whose revalidation the kernel resent at a plain restart: the drop nobody owed
// makes the kernel discard the answer. The adoption run must count that EIO, as it did while the
// run excused such an EIO only at a node's resume (seeds 2 and 76 of the first 150 catch it so),
// not at any drop the mount itself chose to make (review of #296, finding 1).
func TestPlantedDropAtEveryRestartFailsTheAdoptionRun(t *testing.T) {
	for _, seed := range []uint64{2, 76} {
		r := newFSRun(t, seed, plants{dropEveryTake: true})
		r.adopting = true
		if err := r.run(); err != nil {
			if !strings.Contains(err.Error(), invErrno) {
				t.Fatalf("seed %d: %v", seed, err)
			}
			t.Logf("seed %d: %v", seed, err)
			continue
		}
		t.Errorf("seed %d: the adoption run passed a successor that drops every file at a plain restart", seed)
	}
}
