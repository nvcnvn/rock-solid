package node

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The purge run's mount sends a write again that a primary refused for an unheard session, as after a
// failover, once no node counts one, and the write lands.
func TestThePurgeRunSendsAgainAWriteRefusedForAnUnheardSession(t *testing.T) {
	again := 0
	for seed := range uint64(12) {
		r := newPurgeRun(t, seed, purgePlants{})
		if err := r.volumes(); err != nil {
			t.Fatal(err)
		}
		r.s.CrashFor(uint32(r.nodesRun.leader())+firstVoter, 30*Interval)
		if !r.until(10*Interval, r.granted) {
			t.Fatalf("seed %d: no node counts an unheard session", seed)
		}
		r.until(core.Tick(seed%4)*100_000, func() bool { return false })
		refused := 0
		r.planted = func() { refused = max(refused, len(r.refused)) }
		if err := errors.Join(r.write(), r.purgeErr); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		again += refused
	}
	if again == 0 {
		t.Error("no write was refused")
	}
	t.Logf("%d writes sent again", again)
}

// A primary that goes on counting a grant the leader no longer does, as one full for good, fails the
// purge run: no write it refuses is sent again.
func TestAPrimaryThatStaysFullFailsThePurgeRun(t *testing.T) {
	r := newPurgeRun(t, 0, purgePlants{})
	if err := r.volumes(); err != nil {
		t.Fatal(err)
	}
	r.take = func(_ *devMachine, o *Output) {
		for i := range o.Grants {
			o.Grants[i].Grant = meta.WritebackBuffer
		}
	}
	r.until(3*Interval, func() bool { return false })
	if r.granted() {
		t.Fatal("a node counts a grant")
	}
	if err := errors.Join(r.write(), r.purgeErr); err == nil {
		t.Fatal("every write was answered OK")
	}
}
