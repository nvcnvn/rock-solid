package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invWbNewBeat = "node 4's first heartbeat in a session after its first holds no grant"

const invWbResumed = "node 4's mount is handed no time left of the session lease its clocks showed before a stop past that lease, until an answer to a heartbeat sent since renews it"

// wbResume is the write-back run's stops of node 4: with pauses, a fault restores node 4 from a
// snapshot, every clock frozen, for longer than the session lease. paused is set from the stop to
// the resume's pass, stale from then until an answer to a heartbeat after lastBeat, the last sent
// before the resume, renews the session, resumes counts the resumes and woke is when each was.
type wbResume struct {
	pauses, paused, stale bool
	// pauseStores stops storage node 5 or 6 instead, in any of the ways clocks stand still.
	pauseStores bool
	// noGreeting plants #35's cause back: the mount greets no voter's loop.
	noGreeting bool
	// idleUntil is when node 4's processes, idle from a storage node's stop on, call again: their
	// open files then see no metadata call while a new owner asks to re-register them.
	idleUntil core.Tick
	// endPause, when set, stops node 4 for that long as the faults end, past its session lease.
	endPause              core.Tick
	lastBeat, staleFrom   uint64
	resumes               int
	woke                  []core.Tick
	resumeErr, newBeatErr error
	// locker is node 4's process relying on a lock across a new session, with its own file
	// (lockFile 1), if the run has one.
	locker   *wbLocker
	lockFile int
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

// stopAtEnd stops node 4 for endPause as the faults end, unless it is down or stopped.
func (w *wbRun) stopAtEnd() {
	if n := w.s.Node(w.sr.id); w.endPause != 0 && n.Up() && !n.Paused() && w.sr.nl.N != nil {
		w.paused = true
		w.s.Pause(w.sr.id, clock.Restore, w.endPause, false)
	}
}

// resumed notes node 4's resume from a pause of the run.
func (w *wbRun) resumed(ev *core.Event) {
	if ev.Kind != core.EvResumed || !w.paused {
		return
	}
	w.paused, w.stale, w.staleFrom = false, true, w.lastBeat
	w.resumes++
	w.woke = append(w.woke, w.s.Time())
}

// renewed ends the stale lease on a renewal of a heartbeat sent since the resume.
func (w *wbRun) renewed(a *meta.SessionAnswer) {
	if w.stale && a.Status == meta.SessionRenewed && a.Request > w.staleFrom {
		w.stale = false
	}
}

// wasHanded checks the time left handed to the mount, and notes what the end of its session takes.
func (w *wbRun) wasHanded(_ *core.Context, id uint64, left core.Tick) {
	w.noteDropped(id)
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

// A stop of node 4 that outlasts the faults ends before the quiet time starts, so every call it
// held returns within that time, as seed 442 of the resume run showed at dd4f0728 (#94); the seed
// draws duplicates, which led its mount into a table-fetch storm before the fetch kept its interval.
func TestAStopOutlastingTheFaultsEndsBeforeTheQuietTime(t *testing.T) {
	w := newWbRun(t, 442)
	w.endPause = 3*meta.SessionLease - 1
	w.inv.Record(invWbResumed, &w.resumeErr)
	if _, err := w.run(); err != nil {
		t.Fatal(err)
	}
	if w.resumes != 1 || len(w.woke) != 1 {
		t.Fatalf("node 4 resumed %d times, at %v, not once from the stop at the faults' end", w.resumes, w.woke)
	}
}

// With 622581ce's leading session handoff planted back, a resume hands the mount the lease its
// clocks showed before the stop.
func TestAPlantedLeadingSessionHandoffFailsTheResumeRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(34, 40); !seeds.Catch(t, &budget, 3, n, func(seed uint64) (bool, error) {
		_, err := runResumed(t, seed, procPlants{resumeSession: true})
		return breaks(err, invWbResumed)
	}) {
		t.Fatal("a resume's leading session handoff fails no seed of the scan from 3 for its rule")
	}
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
	d := core.Tick(w.rng.Below(uint64(2 * meta.SessionLease)))
	w.s.Pause(id, stop, d, w.rng.Below(2) == 0)
	w.resumes++
	if w.rng.Below(2) == 0 {
		w.idleUntil = max(w.idleUntil, w.s.Time()+d+2*meta.SessionLease)
	}
}

// A storage node's process stopped and continued, in each way its clocks may stand still, its device
// loops resuming in seeded orders with mail in flight between them and the node's loop, answers
// every chunk write of node 4's mount while min_live holds, and no new owner of a group waits a
// lease on the mount to re-register (#35).
func TestAStoppedStorageProcessResumesEveryLoop(t *testing.T) {
	resumes, ran := 0, 0
	seeds.Run(t, 1, 3, func(seed uint64) {
		w := newStoppedStoreRun(t, seed)
		if _, err := w.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		resumes += w.resumes
		ran++
	})
	if (seeds.Default() || ran >= 10) && resumes == 0 {
		t.Fatalf("none of %d seeds stopped a storage node", ran)
	}
}

const invWbReregistered = "no new owner of a group asks to evict node 4's session for not re-registering within a lease"

// newStoppedStoreRun is the write-back run stopping storage node 5 or 6, node 4's loop 0, its
// mount's, unlisted as a client daemon's: an owner's ask reaches it only on a connection it opened.
func newStoppedStoreRun(t *testing.T, seed uint64) *wbRun {
	w := newWbRun(t, seed)
	w.pauses, w.pauseStores = true, true
	w.s.Node(w.sr.id).UnlistLoop(0)
	w.inv.Register(invWbReregistered, w.unregistered)
	return w
}

// unregistered fails on an eviction a group's owner asked of a session it waited on to re-register.
func (w *wbRun) unregistered() error {
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil {
				for _, a := range d.sv.EvictAsks() {
					if a.Inode == 0 {
						return fmt.Errorf("group %d's owner on node %d asked at %d to evict session %d", a.Group, sr.id, a.At, a.Session)
					}
				}
			}
		}
	}
	return nil
}

// ungreet drops the mount's greetings of voters, Reads under token 0, when noGreeting is planted.
func (w *wbRun) ungreet(c *core.Context) {
	if !w.noGreeting {
		return
	}
	w.out.Actions = slices.DeleteFunc(w.out.Actions, func(a core.Action) bool {
		_, kind, token, _ := meta.Peek(&a.Msg)
		if a.Kind != core.ActNetSend || kind != meta.KindRead || token != 0 {
			return false
		}
		if a.Msg.Buf != core.NoBuf {
			c.Pool.Free(a.Msg.Buf)
		}
		return true
	})
}

// With #35's cause planted back, a mount greeting no voter's loop, a stopped storage process fails
// the run: a new owner's asks to re-register never reach the mount.
func TestAPlantedMissingGreetingFailsTheStoppedStorageRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := 60; !seeds.Catch(t, &budget, 94, n, func(seed uint64) (bool, error) {
		w := newStoppedStoreRun(t, seed)
		w.noGreeting = true
		_, err := w.run()
		return breaks(err, invWbReregistered)
	}) {
		t.Fatal("a mount greeting no voter fails no seed of the stopped storage run")
	}
}

// firstBeat checks invWbNewBeat on w.beat, the first heartbeat of its session.
func (w *wbRun) firstBeat() {
	if w.beatSession == 0 || w.newBeatErr != nil {
		return
	}
	for _, p := range w.beat.Pools {
		if p.Held != 0 {
			w.newBeatErr = fmt.Errorf("at %d node 4's first heartbeat in session %d, after session %d, holds a grant of %d blocks of pool %d", w.s.Time(), w.beat.Session, w.beatSession, p.Held, p.Pool)
		}
	}
}
