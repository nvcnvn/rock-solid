package node

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// stuck reports the calls of node 4's processes, the locker's among them, invoked over half the
// quiet time before the run's end that have not returned: once the faults stop, every call
// returns, with or without an error.
func (w *wbRun) stuck() error {
	calls := sim.Calls{Drop: w.dropAnswer}
	for i, op := range w.hist.Ops() {
		calls.Open(uint64(i), fmt.Sprintf("client %d's call %v", op.Client, op.Input), op.Invoke)
		if op.Done {
			calls.Answer(uint64(i))
		}
	}
	err := calls.Unanswered(w.s.Time() - wbQuiet/2)
	if err != nil {
		w.t.Logf("mount:\n%s", w.g.Dump(nil))
		err = fmt.Errorf("at %d: %w\n%s", w.s.Time(), err, w.ring.write(nil))
	}
	return err
}

// A call of a process whose answer is lost fails the write-back run.
func TestADroppedAnswerFailsTheWriteBackRun(t *testing.T) {
	w := newWbRun(t, wbFirstSeed)
	w.dropAnswer = 3
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), "still unanswered") {
		t.Fatalf("a call without its answer passes the run: %v", err)
	}
}
