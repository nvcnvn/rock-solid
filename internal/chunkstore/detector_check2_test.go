package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// #197 with a node off: a 3-disk rep3 pool with disk 3's node powered off, then two write bursts
// within flap_window stall disks 1 and 2 together. A silent disk cannot share a stall, so the
// Two failing disks of a 3-disk pool stalling together cannot hide behind each other: one other
// disk of two is not more than half, so each is found failed at its second stall.
func TestTwoFailingDisksOfThreeAreFoundFailed(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	for _, at := range []core.Tick{3 * sec, 33 * sec} {
		h.beats(at, at, 1, 2)
		h.beat(at, 1, MemberTimeoutAfter+200_000, false)
		h.beat(at, 2, MemberTimeoutAfter+200_000, false)
		h.publish()
		h.beats(at+sec, at+10*sec)
		h.publish()
	}
	for id := uint32(1); id <= 2; id++ {
		if st := h.d.Stalls(id, h.ctx.Now); st.Failed != FailedAgain {
			t.Errorf("disk %d, stalled twice with one other disk of three, is %+v, want found failed", id, st)
		}
	}
}

// A disk whose oldest I/O stays past member_timeout but under node_down_after at every heartbeat
// (each I/O completes, the next is as slow) never has a normal heartbeat to be weighed at. Held
// A new leader's detector starts with nothing judged: a disk it inherited down that then stalls is
// weighed at its next normal heartbeat (rejoins, first stall), and its second lone stall within
// flap_window of that is found failed; the old leader's first stall is not carried.
func TestANewLeaderWeighsAnInheritedDisksStall(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beats(3*sec, 3*sec, 1)
	h.beat(3*sec, 1, MemberTimeoutAfter, false)
	h.d = NewDetector(&h.rec, 20*sec, new(uint64))
	h.publish()
	h.beats(21*sec, 21*sec, 1)
	h.beat(21*sec, 1, MemberTimeoutAfter, false)
	h.beats(22*sec, 23*sec)
	h.publish()
	h.wantUp(1)
	if st := h.d.Stalls(1, h.ctx.Now); st.Failed != "" || !st.Stalled {
		t.Fatalf("an inherited disk's first stall seen: %+v, want stalled, not failed", st)
	}
	h.beats(40*sec, 40*sec, 1)
	h.beat(40*sec, 1, MemberTimeoutAfter, false)
	h.beats(41*sec, 42*sec)
	if st := h.d.Stalls(1, h.ctx.Now); st.Failed != FailedAgain {
		t.Fatalf("its second lone stall: %+v, want found failed", st)
	}
}

// Each node heartbeats on its own phase, so one burst's stalls reach the leader up to a heartbeat
// apart: disk 1 reports it first, disks 2 and 3 0.4 s and 0.8 s later. Twice within flap_window,
// that is still the pool's load: none is found failed.
func TestAPoolWideStallOnStaggeredHeartbeatsIsNotAFailure(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	const phase = core.Tick(400_000)
	for _, at := range []core.Tick{3 * sec, 33 * sec} {
		for k := range core.Tick(11) {
			for id := uint32(1); id <= 3; id++ {
				oldest := core.Tick(0)
				if k == 0 {
					oldest = MemberTimeoutAfter + 200_000
				}
				h.beat(at+k*sec+core.Tick(id-1)*phase, id, oldest, false)
			}
			h.publish()
		}
	}
	for id := uint32(1); id <= 3; id++ {
		if st := h.d.Stalls(id, h.ctx.Now); st.Failed != "" {
			t.Errorf("disk %d, stalled twice with its pool on staggered heartbeats, is found failed: %s", id, st.Failed)
		}
	}
}
