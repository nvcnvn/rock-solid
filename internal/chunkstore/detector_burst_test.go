package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A burst of writes on slow drives stalls every disk of a pool at the same heartbeats, and a second
// burst within flap_window stalls them all again (#197: a second, 1 GiB write renewed the marks on
// all three disks). That is the load, not a failing disk: none is found failed, so status advises
// no drain of every disk of the pool. One disk stalling twice while the others do not is still
// found failed.
func TestAPoolWideStallTwiceIsNotAFailure(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	for _, at := range []core.Tick{3 * sec, 33 * sec} {
		for id := uint32(1); id <= 3; id++ {
			h.beat(at, id, MemberTimeoutAfter+200_000, false)
		}
		h.publish()
		h.beats(at+sec, at+10*sec)
		h.publish()
	}
	for id := uint32(1); id <= 3; id++ {
		if failed, _ := h.d.Marked(id, h.ctx.Now); failed {
			t.Errorf("disk %d, stalled twice with every disk of its pool, is found failed", id)
		}
	}

	h = newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	for _, at := range []core.Tick{3 * sec, 33 * sec} {
		h.beats(at, at, 1)
		h.beat(at, 1, MemberTimeoutAfter+200_000, false)
		h.publish()
		h.beats(at+sec, at+10*sec)
		h.publish()
	}
	if failed, _ := h.d.Marked(1, h.ctx.Now); !failed {
		t.Error("disk 1, stalled twice alone, is not found failed")
	}
}

// A stall is weighed once, at the first normal heartbeat after it: a disk flap damping holds down
// past that heartbeat is not found failed by its own stall counted again at the next.
func TestAStallIsWeighedOnce(t *testing.T) {
	h := newDetector(t, 4, rep3Pool, sec)
	at := sec
	for range FlapCount {
		h.beats(at, at+4*sec)
		h.beats(at+5*sec, at+10*sec, 4)
		h.at(at + 10*sec)
		h.publish()
		at += 10 * sec
		h.beats(at, at)
		h.publish()
		at += sec
	}
	h.beats(at, at, 4)
	h.beat(at, 4, MemberTimeoutAfter, false)
	h.beats(at+sec, at+3*sec)
	if st, _ := h.d.Down(4); !st.Damped || !st.Stalled {
		t.Fatalf("disk 4 is %+v, want damped and stalled", st)
	}
	if st := h.d.Stalls(4, h.ctx.Now); st.Failed != "" {
		t.Fatalf("a damped disk stalled once is found failed: %+v", st)
	}
}
