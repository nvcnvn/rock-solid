package node

import (
	"fmt"
	"strings"
	"testing"
)

// fuseRead is FUSE_READ's opcode.
const fuseRead = 15

// A read of the read-back that never comes back, or whose chunk reads never do, fails the run once wbQuiet passed with no
// byte, however much was read before.
func TestReviewAReadThatHangsFailsTheReadBack(t *testing.T) {
	for _, kernel := range []bool{true, false} {
		for _, after := range []int{1, 1 << 20} {
			t.Run(fmt.Sprintf("kernel %v after %d", kernel, after), func(t *testing.T) {
				t.Parallel()
				w := newWbRun(t, wbFirstSeed)
				w.hangBack, w.hangKernel = after, kernel
				_, err := w.run()
				if late := w.s.Time() - w.hungAt; w.hungAt == 0 || late > wbQuiet+Interval {
					t.Errorf("the read-back ended %d µs after the first lost read", late)
				}
				if err == nil || !strings.Contains(err.Error(), "and no more for") {
					t.Fatalf("a read that hangs after %d bytes passes the read-back at %d: %v", w.backBytes, w.s.Time(), err)
				}
				t.Log(err)
			})
		}
	}
}
