package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// nextLeader has a new leader take over at at, from the marks and health the disk record holds of the last one's detector.
func (h *dharness) nextLeader(at core.Tick) {
	ds := h.rec.Disks()
	for i := range ds {
		m, since := h.d.Mark(ds[i].ID)
		ds[i].Up, ds[i].DownSince, ds[i].Health = m == MarkUp, since, h.d.Health(ds[i].ID)
	}
	h.rec = NewDiskRecord(ds)
	h.d = NewDetector(&h.rec, at, new(uint64))
	h.publish()
}

// stall has disk 1 stall at at and heartbeat normally a second later, beside its pool's other disks.
func (h *dharness) stall(at core.Tick) {
	h.beats(at, at, 1)
	h.beat(at, 1, MemberTimeoutAfter, false)
	h.publish()
	h.beats(at+sec, at+sec)
	h.publish()
}

// A disk down for silence is up at its first normal heartbeat to a new leader. One down for a stall or a failure is up
// slow_disk_window after its mark, however often the leader changes, unless it stalls again meanwhile or a PG needs it.
func TestANewLeaderHoldsADiskForItsOwnCause(t *testing.T) {
	needed := rep3Pool
	needed.MinLive = 3
	stallAt := func(age core.Tick) func(h *dharness) {
		return func(h *dharness) { h.beat(3*sec, 1, age, false) }
	}
	for _, c := range []struct {
		name        string
		pool        Pool
		down        func(h *dharness)
		again, back core.Tick
	}{
		{"silent", rep3Pool, func(h *dharness) { h.beats(3*sec, 10*sec, 1) }, 0, 21 * sec},
		{"stalled once", rep3Pool, stallAt(MemberTimeoutAfter), 0, 63 * sec},
		{"stalled for node_down_after", rep3Pool, stallAt(NodeDownAfter), 0, 63 * sec},
		{"stalled again", rep3Pool, stallAt(MemberTimeoutAfter), 55 * sec, 116 * sec},
		{"needed", needed, stallAt(MemberTimeoutAfter), 0, 21 * sec},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newDetector(t, 3, c.pool, sec)
			h.beats(sec, 2*sec)
			c.down(h)
			if down, _ := h.down(1); !down {
				t.Fatal("the disk is up")
			}
			h.publish()
			for at := core.Tick(20 * sec); at <= 120*sec; at += sec {
				if at%(10*sec) == 0 && at <= 50*sec {
					h.nextLeader(at)
					continue
				}
				if at == c.again {
					h.beats(at, at, 1)
					h.beat(at, 1, MemberTimeoutAfter, false)
				} else {
					h.beats(at, at)
				}
				if down, _ := h.down(1); down != (at < c.back) {
					t.Fatalf("at %d s the disk is down %v, want it up from %d s", at/sec, down, c.back/sec)
				}
			}
		})
	}
}

// Five stalls within flap_window damp a disk, the first four under earlier leaders: it is up flap_window after its last mark,
// however often the leader changes meanwhile.
func TestADampedDisksWaitGoesOnAcrossLeaders(t *testing.T) {
	h := newDetector(t, 4, rep3Pool, sec)
	h.beats(sec, 2*sec)
	last := core.Tick(0)
	for k := range core.Tick(FlapCount) {
		last = (10 + 70*k) * sec
		h.nextLeader(last - 5*sec)
		h.beats(last-4*sec, last-sec)
		h.wantUp(1)
		h.stall(last)
		h.beats(last+2*sec, last+64*sec)
	}
	for at := last + 65*sec; at < last+FlapWindow+10*sec; at += sec {
		if at%(50*sec) == 0 {
			h.nextLeader(at)
			continue
		}
		h.beats(at, at)
		if down, _ := h.down(1); down != (at < last+FlapWindow) {
			t.Fatalf("%d s after its last mark the disk is down %v", (at-last)/sec, down)
		}
	}
}
