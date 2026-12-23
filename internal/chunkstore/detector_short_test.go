package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// short is a heartbeat at t of disks whose stores refuse recovery copies for want of room, carrying lats.
func (h *dharness) short(t core.Tick, disks []uint32, lats ...Latency) {
	h.at(t)
	rp := Report{ID: 1, Latencies: lats}
	for _, d := range disks {
		rp.Disks = append(rp.Disks, DiskState{Log: logOf(d), Full: true, Short: true})
	}
	h.send(AppendReport(nil, &rp), disks[0]-1)
}

// wantServing fails the test if some PG has fewer than min_live live members by the table's and the detector's marks.
func (h *dharness) wantServing() {
	h.t.Helper()
	for i := range h.table.Pools[0].PGs {
		if n := h.d.live(&h.table.Pools[0].PGs[i]); n < int(h.pool.MinLive) {
			h.t.Fatalf("at %d: PG %d has %d live members", h.ctx.Now, i, n)
		}
	}
}

// A disk that only refuses recovery copies for want of room is marked down where its PGs keep min_live members
// without it, and stays up where one would not, whichever came first: the lack of room or the other member's loss. It is
// marked down once that member was back for slow_disk_window, and the PG it stays up for is named meanwhile.
func TestADiskShortOfRoomForCopiesStaysUpWhileAPGNeedsIt(t *testing.T) {
	t.Parallel()
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.short(3*sec, []uint32{1})
	h.wantDown(1, 3*sec)
	h.publish()

	now := 4 * sec
	step := func(away bool) {
		skip := []uint32{1}
		if away {
			skip = append(skip, 3)
		}
		h.beats(now, now, skip...)
		h.publish()
		h.short(now, []uint32{1})
		h.publish()
		now += sec
	}
	for range 2 {
		for end := now + NodeDownAfter + 2*sec; now < end; {
			step(true)
		}
		h.wantUp(1)
		h.wantServing()
		if _, ok := h.d.ShortKept(1); !ok {
			t.Fatal("no PG is named as needing disk 1")
		}
		back := now
		for now < back+SlowDiskWindow-sec {
			step(false)
			h.wantUp(1)
		}
		h.wantUp(3)
		if pg, ok := h.d.ShortKept(1); ok {
			t.Fatalf("PG %v needs disk 1 with every member up", pg)
		}
		for range 3 {
			step(false)
		}
		if down, _ := h.down(1); !down {
			t.Fatal("disk 1 is up though no PG has needed it for slow_disk_window")
		}
	}
}

// A member that comes and goes does not take a disk short of room for copies down and up with it.
func TestAMemberThatComesAndGoesDoesNotFlapADiskShortOfRoom(t *testing.T) {
	t.Parallel()
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, sec)
	h.beats(2*sec, 8*sec, 3)
	h.publish()
	var marks int
	for now := 9 * sec; now < 600*sec; now += sec {
		skip := []uint32{1}
		if now/(20*sec)%2 == 0 {
			skip = append(skip, 3)
		}
		h.beats(now, now, skip...)
		h.publish()
		was, _ := h.down(1)
		h.short(now, []uint32{1})
		if is, _ := h.down(1); is != was {
			marks++
		}
		h.publish()
		h.wantServing()
	}
	if marks != 0 {
		t.Fatalf("disk 1's mark changed %d times", marks)
	}
}

// Two disks that may each go down alone, found so in one heartbeat, are judged one after the other: the second stays up.
func TestADiskShortOfRoomIsJudgedAfterTheOtherMarksOfItsStep(t *testing.T) {
	t.Parallel()
	lats := func(slow core.Tick) []Latency { return []Latency{{1, 1_000}, {2, slow}, {3, 1_000}} }
	t.Run("two short of room", func(t *testing.T) {
		h := newDetector(t, 3, rep3Pool, sec)
		h.beats(sec, 2*sec)
		h.short(3*sec, []uint32{1, 2})
		h.wantServing()
		h.wantDown(1, 3*sec)
		h.wantUp(2)
	})
	for _, first := range []bool{false, true} {
		t.Run("a slow one", func(t *testing.T) {
			h := newDetector(t, 3, rep3Pool, sec)
			at := 2*sec + SlowDiskWindow
			for now := 2 * sec; now < at; now += sec {
				h.beats(now, now)
				h.beat(now, 3, 0, false, lats(1_000_000)...)
			}
			if first {
				h.beat(at, 3, 0, false, lats(1_000_000)...)
				h.wantDown(2, at)
			}
			h.short(at, []uint32{1}, lats(1_000_000)...)
			h.wantServing()
			one, _ := h.down(1)
			two, _ := h.down(2)
			if one == two || two != first {
				t.Fatalf("disk 1 is down %v and disk 2 %v", one, two)
			}
		})
	}
	t.Run("one in maintenance", func(t *testing.T) {
		h := newDetector(t, 3, rep3Pool, sec)
		h.beats(sec, 2*sec)
		mark := func(m Mark) {
			for i := range h.table.Pools[0].PGs {
				ms := h.table.Pools[0].PGs[i].Members
				for j := range ms {
					if ms[j].Disk == 2 {
						ms[j].Mark = m
					}
				}
			}
		}
		// A member in maintenance counts as live, until its mark ends as down.
		mark(MarkMaint)
		h.short(3*sec, []uint32{1})
		h.wantServing()
		h.wantDown(1, 3*sec)
		mark(MarkDown)
		h.short(4*sec, []uint32{1})
		h.wantServing()
		h.wantUp(1)
	})
}

// A log with no room for a decision takes its disk down at once whatever its PGs need, also one that refuses copies too, and
// so does the full of a node of an older release, which does not say which it is.
func TestADiskWithNoRoomForADecisionIsMarkedDownThoughAPGNeedsIt(t *testing.T) {
	t.Parallel()
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, sec)
	h.beats(2*sec, 8*sec, 3)
	h.publish()
	h.short(9*sec, []uint32{1})
	h.wantUp(1)
	h.at(10 * sec)
	h.send(AppendReport(nil, &Report{ID: 1, Disks: []DiskState{{Log: logOf(1), Full: true}}}), 0)
	h.wantDown(1, 10*sec)

	s := &Store{full: true, copies: copyShort{full: true}}
	if !s.Full() || s.CopyShort() {
		t.Fatalf("a store with no room for a decision that refuses copies too: full %v, short for copies only %v", s.Full(), s.CopyShort())
	}
}
