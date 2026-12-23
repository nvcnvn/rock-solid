package meta

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The daemon hears a refusal as what it is: heard as a dropped proposal, it would send the request for ever.
func TestAForgottenAnswerCrossesTheWire(t *testing.T) {
	pool := sim.NewPool(1<<20, 1<<12)
	var msg core.Msg
	if err := EncodeAnswer(pool, 1, &Answer{Token: 3, Result: Result{FailedCheck: -1}, Err: ErrForgotten}, &msg); err != nil {
		t.Fatal(err)
	}
	var a Answer
	if err := DecodeAnswer(pool, &msg, &a); err != nil || !errors.Is(a.Err, ErrForgotten) || a.Token != 3 {
		t.Fatalf("decoded %+v, %v", a, err)
	}
}

// Request 0 is where the mark is kept, so no request may be stored there.
func TestARequestNumbered0IsRefused(t *testing.T) {
	for id, want := range map[uint64]error{0: ErrBadReplay, 1: nil} {
		x := Txn{Ops: []Op{Update(b("n"), 0, Add, 1)}, Replay: replayKey(1, id)}
		if _, err := x.Check(); !errors.Is(err, want) {
			t.Errorf("request %d: %v, want %v", id, err, want)
		}
	}
}

// A mark that is no number refuses the request on every replica rather than let it run as if none were kept.
func TestAMarkThatIsNoNumberRefuses(t *testing.T) {
	s := newTestState(t)
	set(s, string(replayKey(1, 0)), "\x00")
	x := Txn{Ops: []Op{Update(b("n"), 0, Add, 1)}, Replay: replayKey(1, 10), Oldest: 10}
	if _, err := apply(t, s, x); !errors.Is(err, ErrMalformed) {
		t.Fatalf("answered %v", err)
	}
}

// A cluster whose nodes move to this build one at a time: the replica on the build from before keeps no mark,
// so its state differs from the others' at the first request that names a higher oldest, and the next
// comparison halts it, as the smaller side.
func TestAReplicaOfABuildWithNoMarksIsHaltedBesideTwoThatKeepThem(t *testing.T) {
	c := newCheckedGroup(t, 3, false, checkEvery)
	l := c.elect()
	f := (l + 2) % 3
	c.n[f].s.State().plant.noMark = true
	c.txn(l, Txn{Ops: []Op{Update(b("n"), 0, Add, 1)}, Replay: replayKey(1, 10), Oldest: 10}, 1)
	c.settle()
	c.runCheck()
	if h := c.haltedReplicas(); !slices.Equal(h, []int{f}) {
		t.Fatalf("replicas %v halted, want %d alone", h, f)
	}
}
