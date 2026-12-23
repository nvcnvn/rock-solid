package node

import (
	"errors"
	"testing"
)

// An invariant that breaks once the run settled, during the probe or as the purges end, must fail the run, as it
// fails the purge run and the write-back run.
func TestReviewSwarmReportsAnInvariantBrokenAfterItSettled(t *testing.T) {
	for name, brk := range map[string]func(w *swarmRun){
		"a punch without the term's lease": func(w *swarmRun) { w.punchErr = errors.New("planted") },
		"a mount's kernel refuses a reply": func(w *swarmRun) { w.mounts[0].kernErr = errors.New("planted") },
		"a node loop's authority":          func(w *swarmRun) { w.authErr = errors.New("planted") },
	} {
		w := newSwarmRun(t, 14, drawSwarm(14), func(w *swarmRun) {
			if w.versions > 0 {
				brk(w)
			}
		})
		if err := w.run(); err == nil && w.inv.Check() != nil {
			t.Errorf("%s: the run passes with %v", name, w.inv.Check())
		} else {
			t.Logf("%s: run %v, check %v", name, err, w.inv.Check())
		}
	}
}
