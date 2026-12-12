package chunkstore

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A chunkstore run's tape names a dropped or repeated message by its chunkstore kind: issue
// #155's cause was a repeated read reply, which the tape must not call a write_reply.
func TestATapeNamesAChunkMessageByItsKind(t *testing.T) {
	r, err := runPrimaryRunOn(t, 5634, nil, false, 2, false, false, true, &rotRun{rng: core.NewRand(5634 ^ 0x707)})
	if err != nil {
		t.Fatal(err)
	}
	faults := 0
	for _, st := range r.c.tape.Steps {
		if strings.Contains(st.What, " goes twice") || strings.Contains(st.What, " is dropped") {
			faults++
			if !strings.Contains(st.What, "chunk_") {
				t.Fatalf("the tape names a chunkstore message %q", st.What)
			}
		}
	}
	if faults == 0 {
		t.Fatal("the run repeated or dropped no message")
	}
}

// A slice says a run of steps that repeats the run just before it, step for step, once: a base
// fetch retried each scrub reads as one line per retry, not the retry's every step again.
func TestASliceSaysARepeatedRunOnce(t *testing.T) {
	tp := sim.NewTapeOn(func() core.Tick { return 0 })
	for i, what := range []string{"order", "ask 1", "refused", "ask 1", "refused", "ask 1", "refused", "lost", "lost"} {
		tp.Steps = append(tp.Steps, sim.Step{At: core.Tick(i), Node: 1, What: what})
	}
	err := slicedOn(tp, factsf(sim.Facts{Nodes: []int{1}, To: 10}, "failed"), nil)
	want := "failed\nthe steps it names:\n  1. at 0: order\n  2. at 1: ask 1\n  3. at 2: refused\n  4. at 3 to 4: steps 2 to 3 again\n" +
		"  5. at 5 to 6: steps 2 to 3 again\n  6. at 7: lost\n  7. at 8: step 6 again"
	if err.Error() != want {
		t.Fatalf("the slice reads\n%s\nwant\n%s", err, want)
	}
}
