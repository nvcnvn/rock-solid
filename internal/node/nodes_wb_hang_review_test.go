package node

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// fuseRead is FUSE_READ's opcode.
const fuseRead = 15

// wbHang plants a read-back whose reads hang once it read hangBack bytes: hangKernel loses the kernel's requests, else the
// mount's reads of chunks are lost. hungAt is when the first was.
type wbHang struct {
	// dropAnswer plants a lost answer (sim.Calls.Drop).
	dropAnswer int

	hangBack   int
	hangKernel bool
	hungAt     core.Tick
}

func (w *wbRun) lose() bool {
	if w.hangBack == 0 || !w.readingBack || w.backBytes < w.hangBack {
		return false
	}
	w.hungAt = cmp.Or(w.hungAt, w.s.Time())
	return true
}

// asked is the kernel's request fr, or nothing if the plant loses it.
func (w *wbRun) asked(fr []byte) [][]byte {
	if w.hangKernel && binary.LittleEndian.Uint32(fr[4:]) == fuseRead && w.lose() {
		return nil
	}
	return [][]byte{fr}
}

// reads is the mount's actions without the reads of chunks the plant loses.
func (w *wbRun) reads(c *core.Context, acts []core.Action) []core.Action {
	return slices.DeleteFunc(acts, func(a core.Action) bool {
		if w.hangBack == 0 || w.hangKernel || a.Kind != core.ActNetSend || a.Msg.Group() {
			return false
		}
		frame, _ := chunkstore.Frame(c.Pool, &a.Msg)
		k, err := chunkstore.Peek(frame)
		return err == nil && k == chunkstore.KindRead && w.lose()
	})
}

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
