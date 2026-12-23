package node

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Chunk reads that stay unanswered fail the read-back once wbQuiet passed with no byte, however much was read before.
func TestAReadThatHangsFailsTheReadBack(t *testing.T) {
	for _, after := range []int{1, 1 << 20} {
		t.Run(fmt.Sprintf("after %d bytes", after), func(t *testing.T) {
			t.Parallel()
			w := newWbRun(t, wbFirstSeed)
			var hungAt core.Tick
			flushed := w.flushed
			w.flushed = func(c *core.Context) {
				flushed(c)
				w.out.Actions = slices.DeleteFunc(w.out.Actions, func(a core.Action) bool {
					if !w.readingBack || w.backBytes < after || a.Kind != core.ActNetSend || a.Msg.Group() {
						return false
					}
					frame, _ := chunkstore.Frame(c.Pool, &a.Msg)
					if k, err := chunkstore.Peek(frame); err != nil || k != chunkstore.KindRead {
						return false
					}
					hungAt = cmp.Or(hungAt, w.s.Time())
					return true
				})
			}
			_, err := w.run()
			if late := w.s.Time() - hungAt; hungAt == 0 || late > wbQuiet+Interval {
				t.Errorf("the read-back ended %d µs after the first lost read", late)
			}
			if err == nil || !strings.Contains(err.Error(), "and no more for") {
				t.Fatalf("a read that hangs after %d bytes passes the read-back at %d: %v", w.backBytes, w.s.Time(), err)
			}
		})
	}
}

// A run an invariant stops as it reads back reports that invariant, not a wait for bytes that did not happen.
func TestARunStoppedInTheReadBackSaysWhy(t *testing.T) {
	w := newWbRun(t, wbFirstSeed)
	w.planted = func() {
		if w.readingBack && w.backBytes > 0 {
			w.stormErr = errors.New("planted")
		}
	}
	if _, err := w.run(); err == nil || !strings.Contains(err.Error(), invStorm) || strings.Contains(err.Error(), "no more for") {
		t.Fatalf("the run ends with %v", err)
	}
}
