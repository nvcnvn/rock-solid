package node

import (
	"fmt"

	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invWbResumed = "node 4's mount is handed no time left of the session lease its clocks showed before a stop past that lease, until an answer to a heartbeat sent since renews it"

// wbResume is the write-back run's stops of node 4: with pauses, a fault restores node 4 from a
// snapshot, every clock frozen, for longer than the session lease. paused is set from the stop to
// the resume's pass, stale from then until an answer to a heartbeat after lastBeat, the last sent
// before the resume, renews the session, and resumes counts the resumes.
type wbResume struct {
	pauses, paused, stale bool
	// pauseStores stops storage node 5 or 6 instead, in any of the ways clocks stand still.
	pauseStores         bool
	lastBeat, staleFrom uint64
	resumes             int
	resumeErr           error
}

// pause stops node 4 past its session lease, its clocks frozen.
func (w *wbRun) pause() {
	if w.pauseStores {
		w.pauseStore()
		return
	}
	n := w.s.Node(w.sr.id)
	if !n.Up() || n.Paused() || w.sr.nl.N == nil {
		return
	}
	d := meta.SessionLease + core.Tick(w.rng.Below(uint64(2*meta.SessionLease)))
	w.paused = true
	w.s.Pause(w.sr.id, clock.Restore, d, w.rng.Below(2) == 0)
}

// resumed notes node 4's resume from a pause of the run.
func (w *wbRun) resumed(ev *core.Event) {
	if ev.Kind != core.EvResumed || !w.paused {
		return
	}
	w.paused, w.stale, w.staleFrom = false, true, w.lastBeat
	w.resumes++
}

// renewed ends the stale lease on a renewal of a heartbeat sent since the resume.
func (w *wbRun) renewed(a *meta.SessionAnswer) {
	if w.stale && a.Status == meta.SessionRenewed && a.Request > w.staleFrom {
		w.stale = false
	}
}

// handed checks the time left handed to the mount.
func (w *wbRun) handed(left core.Tick) {
	if w.stale && left > 0 && w.resumeErr == nil {
		w.resumeErr = fmt.Errorf("at %d node 4's mount was handed %d left of a lease before its renewal since the resume", w.s.Time(), left)
	}
}

func runResumed(t *testing.T, seed uint64, plants procPlants) (int, error) {
	w := newWbRun(t, seed)
	w.pauses = true
	w.sr.nl.plants = plants
	w.inv.Record(invWbResumed, &w.resumeErr)
	_, err := w.run()
	return w.resumes, err
}

// A process stopped past its session lease, every clock frozen, and continued hands its mount no
// lease before an answer to a heartbeat sent since renews it, so the mount sends no chunk write or
// Txn under the lease its clocks showed before the stop (#43).
func TestAResumedProcessEndsItsLeaseBeforeItsMountsSession(t *testing.T) {
	resumes := 0
	seeds.Run(t, 1, 3, func(seed uint64) {
		n, err := runResumed(t, seed, procPlants{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		resumes += n
	})
	if seeds.Default() && resumes == 0 {
		t.Fatal("no seed resumed node 4")
	}
}

// With 622581ce's leading session handoff planted back, a resume hands the mount the lease its
// clocks showed before the stop.
func TestAPlantedLeadingSessionHandoffFailsTheResumeRun(t *testing.T) {
	_, err := runResumed(t, 1, procPlants{resumeSession: true})
	if err == nil || !strings.Contains(err.Error(), invWbResumed) {
		t.Fatalf("a resume's leading session handoff fails no seed for its rule: %v", err)
	}
	t.Log(err)
}

// pauseStore stops storage node 5 or 6, unless one is down or stopped, so min_live holds.
func (w *wbRun) pauseStore() {
	for _, sr := range w.ns[1:] {
		if n := w.s.Node(sr.id); !n.Up() || n.Paused() {
			return
		}
	}
	id := w.ns[1+w.rng.Below(uint64(len(w.ns)-1))].id
	stop := clock.Stop(1 + w.rng.Below(uint64(clock.HeldMigration)))
	w.s.Pause(id, stop, core.Tick(w.rng.Below(uint64(2*meta.SessionLease))), w.rng.Below(2) == 0)
	w.resumes++
}

// A storage node's process stopped and continued, in each way its clocks may stand still, its device
// loops resuming in seeded orders with mail in flight between them and the node's loop, answers
// every chunk write of node 4's mount while min_live holds (#35).
func TestAStoppedStorageProcessResumesEveryLoop(t *testing.T) {
	seeds.Run(t, 1, 3, func(seed uint64) {
		w := newWbRun(t, seed)
		w.pauses, w.pauseStores = true, true
		if _, err := w.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if w.resumes == 0 {
			t.Fatalf("seed %d: no storage node stopped", seed)
		}
	})
}
