package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// Planted, a successor that drops every adopted file at its take, a host that never slept too,
// fails EIO the read whose revalidation the kernel resent at a plain restart: the drop nobody owed
// makes the kernel discard the answer. The adoption run must count that EIO, as it did while the
// run excused such an EIO only at a node's resume (26 of 31 seeds catch it so),
// not at any drop the mount itself chose to make (review of #296, finding 1).
func TestPlantedDropAtEveryRestartFailsTheAdoptionRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 3, seeds.For(26, 31), func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{dropEveryTake: true})
		r.adopting = true
		return breaks(r.run(), invErrno)
	}) {
		t.Error("no seed's adoption run failed under a successor that drops every file at a plain restart")
	}
}
