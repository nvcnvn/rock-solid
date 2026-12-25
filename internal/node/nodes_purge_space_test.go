package node

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The purge run's mount writes while the nodes count a session their new leader has not heard from, as after a failover:
// no write is refused for space, and those that waited land once no node counts one.
func TestThePurgeRunsWritesWaitForAnUnheardSession(t *testing.T) {
	waited := 0
	run := func(seed uint64) {
		r := newPurgeRun(t, seed, purgePlants{})
		if err := r.volumes(); err != nil {
			t.Fatal(err)
		}
		r.s.CrashFor(uint32(r.nodesRun.leader())+firstVoter, 30*Interval)
		if !r.until(10*Interval, r.unheard) {
			return
		}
		r.until(core.Tick(seed%4)*100_000, func() bool { return false })
		left := 0
		r.planted = func() {
			if r.unheard() {
				left = r.vols*r.files*fileChunks - r.written
			}
		}
		if err := errors.Join(r.write(), r.purgeErr); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		waited += left
	}
	seeds.Run(t, 0, 12, run)
	if !seeds.Meet(t, 12, seeds.For(21, 40), func() bool { return waited != 0 }, run) {
		t.Error("no write waited")
	}
	t.Logf("%d writes waited", waited)
}

// A primary that takes what it counts for unheard sessions for grants it knows, as one of a release before the leader told
// them apart, fails the purge run: it refuses a write for space, which its client does not send again.
func TestAPrimaryThatStaysFullFailsThePurgeRun(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.volumes(); err != nil {
		t.Fatal(err)
	}
	r.take = func(_ *devMachine, o *Output) {
		for i := range o.Grants {
			o.Grants[i].Grant, o.Grants[i].Unheard = meta.WritebackBuffer, 0
		}
	}
	r.until(3*Interval, func() bool { return false })
	if err := errors.Join(r.write(), r.purgeErr); err == nil {
		t.Fatal("every write was answered OK")
	}
}
