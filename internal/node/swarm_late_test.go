package node

import (
	"errors"
	"strings"
	"testing"
)

// What breaks only once the calls of the jobs ended fails the run: an invariant broken while the probe or the purges
// run, and a file that lacks what an fsync answered.
func TestTheSwarmRunSeesWhatBreaksAtItsEnd(t *testing.T) {
	d := swarmDraw{disk: runDisk{replicas: 2}}
	for i := range d.jobs {
		d.jobs[i] = jobSync
	}
	for want, plant := range map[string]func(w *swarmRun){
		invSwarmKernel: func(w *swarmRun) {
			if w.versions > 0 {
				w.mounts[0].kernErr = errors.New("planted")
			}
		},
		"read-back of c2: offset 0 holds": func(w *swarmRun) {
			if w.draining && w.drained() {
				w.syncs[2].synced[0] = 1 << 31
			}
		},
	} {
		if err := newSwarmRun(t, 1, d, plant).run(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want a failure with %q, the run ends with %v", want, err)
		}
	}
}
