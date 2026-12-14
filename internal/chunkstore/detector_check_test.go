package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// burst is the pool's load on every disk still up, and neither is found failed.
func TestAPoolWideStallWithANodeOffIsNotAFailure(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beats(3*sec, 9*sec, 3)
	h.publish()
	if down, _ := h.down(3); !down {
		t.Fatal("disk 3, silent, is not down")
	}
	for _, at := range []core.Tick{10 * sec, 40 * sec} {
		for id := uint32(1); id <= 2; id++ {
			h.beat(at, id, MemberTimeoutAfter+200_000, false)
		}
		h.publish()
		h.beats(at+sec, at+10*sec, 3)
		h.publish()
	}
	for id := uint32(1); id <= 2; id++ {
		if st := h.d.Stalls(id, h.ctx.Now); st.Failed != "" {
			t.Errorf("disk %d, stalled twice with every disk of its pool still up, is found failed: %s", id, st.Failed)
		}
	}
}
