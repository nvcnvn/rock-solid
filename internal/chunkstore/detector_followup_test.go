package chunkstore

import "testing"

// down as "stalled" for flap_window, it should be found failed, not read as a first short stall.
func TestADiskStalledForFlapWindowIsFoundFailed(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	for at := 3 * sec; at <= 3*sec+FlapWindow; at += sec {
		h.beats(at, at, 1)
		h.beat(at, 1, 2*MemberTimeoutAfter, false)
	}
	if st := h.d.Stalls(1, h.ctx.Now); st.Failed == "" {
		down, _ := h.d.Down(1)
		t.Errorf("disk 1, stalled at every heartbeat for flap_window, is not found failed: %+v, down %+v", st, down)
	}
}
