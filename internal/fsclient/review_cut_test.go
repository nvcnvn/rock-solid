package fsclient

import (
	"errors"
	"strings"
	"testing"
)

// Review (dumps), blocker: a per-pass check that a cut pass broke is reported at the next invariant check, after the
// cut daemon crashed and its successor took its place in the dump, so " pass cut after N writes" never reaches it.
// About 6 dumps in 10 name it.
func TestReviewDumpsCutLineReachesAFailureDump(t *testing.T) {
	var cuts, failures, named int
	for seed := uint64(1); seed <= 20 && named == 0; seed++ {
		r := newFSRun(t, seed, plants{})
		r.adopting = true
		r.inv.Register("review: a check the cut pass broke", func() error {
			if r.adopt.cuts > 0 {
				return errors.New("a per-pass check failed on a cut pass")
			}
			return nil
		})
		err := r.run()
		cuts += r.adopt.cuts
		if err == nil {
			continue
		}
		failures++
		if strings.Contains(err.Error(), "pass cut after") {
			named++
		} else {
			t.Logf("seed %d: the failure dump does not name the cut pass", seed)
		}
	}
	t.Logf("%d cuts, %d failures after a cut, %d dumps name it", cuts, failures, named)
	if failures > 0 && named == 0 {
		t.Errorf("no failure dump after a cut names it")
	}
}
