package chunkstore

import (
	"slices"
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

// Ten unshared stalls in a day take a disk out of use, whoever leads, and neither a normal day nor a new leader brings it back;
// an operator does, and its count starts again. A disk that goes silent as often stays in use.
func TestADiskThatKeepsFlickeringIsOutUntilTakenBack(t *testing.T) {
	const hour = 3600 * sec
	for _, changes := range []bool{false, true} {
		h := newDetector(t, 4, rep3Pool, sec)
		for k := range core.Tick(DefaultFlickerLimit) {
			if st := h.d.Flicker(1, h.ctx.Now); st.Out || st.Count != int(k) {
				t.Fatalf("after %d flickers: %+v", k, st)
			}
			at := (k + 1) * 2 * hour
			h.beats(at-60*sec, at-60*sec)
			h.beats(at-59*sec, at-50*sec, 2)
			if changes {
				h.nextLeader(at - 10*sec)
			}
			h.beats(at-9*sec, at-sec)
			h.wantUp(1)
			h.stall(at)
			h.beats(at+2*sec, at+11*sec)
		}
		at := h.ctx.Now
		h.publish()
		h.beats(at+sec, at+1200*sec)
		// Every node restarts, and the disk's is the first back.
		at += 1300 * sec
		h.nextLeader(at)
		h.publish()
		h.beats(at+sec, at+10*sec)
		if st, down := h.d.Down(1); !down || !st.Out {
			t.Fatalf("20 minutes after its tenth flicker the disk is %+v, down %v", st, down)
		}
		h.wantUp(2)
		h.d.TakeBack(1)
		h.beats(at+11*sec, at+11*sec)
		h.wantUp(1)
		h.stall(at + 20*sec)
		h.wantUp(1)
	}
}

// A disk at its limit stays in use when a PG would go below min_live without it, when more than half its pool flickers too, and
// when its pool's limit is 0; one already out comes back to a PG that cannot serve without it.
func TestADiskAtItsFlickerLimitStaysWhereItIsNeeded(t *testing.T) {
	tired := func(h *dharness, ids ...uint32) {
		for _, id := range ids {
			w := h.d.watch(id)
			w.flickers = nil
			for k := range core.Tick(DefaultFlickerLimit - 1) {
				w.flickers = append(w.flickers, k*sec)
			}
		}
	}
	const at = 2000 * sec
	start := func(pool Pool) *dharness {
		h := newDetector(t, 3, pool, at-10*sec)
		h.beats(at-9*sec, at-sec)
		return h
	}
	never := rep3Pool
	never.FlickerLimit = flickerNever
	strict := rep3Pool
	strict.MinLive = 3
	for _, c := range []struct {
		name  string
		pool  Pool
		tired []uint32
		out   bool
	}{
		{"alone", rep3Pool, []uint32{1}, true},
		{"needed", strict, []uint32{1}, false},
		{"half the pool", rep3Pool, []uint32{1, 2}, false},
		{"limit 0", never, []uint32{1}, false},
	} {
		h := start(c.pool)
		tired(h, c.tired...)
		h.stall(at)
		if st := h.d.Flicker(1, h.ctx.Now); st.Out != c.out || st.Count != DefaultFlickerLimit {
			t.Errorf("%s: %+v, want out %v", c.name, st, c.out)
		}
	}
	h := start(rep3Pool)
	tired(h, 1)
	h.stall(at)
	h.beats(at+2*sec, at+9*sec, 2)
	h.publish()
	h.beats(at+10*sec, at+16*sec, 2)
	h.wantUp(1)
}

// A short restart of two disks' node, one of them out of use, brings the other back within a second or so: a PG that cannot serve
// meanwhile does not take the disk out of use back, whichever is heard first.
func TestARestartOfItsNodeDoesNotTakeAnOutDiskBack(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	w := h.d.watch(1)
	for range DefaultFlickerLimit - 1 {
		w.flickers = append(w.flickers, 2*sec)
	}
	h.stall(3 * sec)
	h.beats(5*sec, 100*sec)
	h.publish()
	h.beats(101*sec, 101*sec, 1, 2)
	h.timeout(101*sec, 2)
	h.beats(102*sec, 103*sec, 1, 2)
	if down, _ := h.down(2); !down {
		t.Fatal("disk 2 is up through its node's restart")
	}
	h.beats(104*sec, 104*sec, 2)
	h.beats(105*sec, 120*sec)
	h.wantUp(2)
	if st, down := h.d.Down(1); !down || !st.Out {
		t.Fatalf("after its node's restart the disk is %+v, down %v", st, down)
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

// One mark is one flicker, though the disk stalls again before it is back up, and a stall its whole pool shares is none.
func TestAFlickerIsOneMarkOfTheDisksOwnMaking(t *testing.T) {
	h := newDetector(t, 4, rep3Pool, sec)
	h.beats(sec, 2*sec)
	want := func(n int) {
		t.Helper()
		if got := h.d.Flicker(1, h.ctx.Now).Count; got != n {
			t.Fatalf("at %d s %d flickers are counted, want %d", h.ctx.Now/sec, got, n)
		}
	}
	h.stall(3 * sec)
	want(1)
	h.beats(5*sec, 700*sec)
	h.beat(700*sec, 1, NodeDownAfter, false)
	h.publish()
	h.beats(701*sec, 709*sec)
	want(2)
	h.stall(710 * sec)
	if down, _ := h.down(1); !down {
		t.Fatal("a disk that stalled for node_down_after is up at once")
	}
	want(2)
	h.nextLeader(712 * sec)
	h.beats(713*sec, 780*sec)
	want(2)
	h.wantUp(1)
	for id := range uint32(4) {
		h.beat(791*sec, id+1, MemberTimeoutAfter, false)
	}
	h.beats(792*sec, 795*sec)
	want(2)
	h.d.pools[0].Pool.FlickerWindow = 10
	if got := h.d.Flicker(1, 712*sec+600*sec).Count; got != 0 {
		t.Fatalf("%d flickers older than the window are counted", got)
	}
}

// A disk of two pools goes by the one that puts up with more flickers, one whose limit is 0 above all.
func TestADiskOfTwoPoolsGoesByTheLongerSuffering(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.stall(3 * sec)
	for _, c := range []struct{ a, b, want uint8 }{{2, 5, 5}, {5, 2, 5}, {2, flickerNever, 0}, {flickerNever, 2, 0}} {
		ps := slices.Concat(h.pools(), h.pools())
		ps[1].ID++
		ps[0].Pool.FlickerLimit, ps[1].Pool.FlickerLimit = c.a, c.b
		h.d.View(&h.table, ps)
		if st := h.d.Flicker(1, h.ctx.Now); st.Limit != int(c.want) || st.Count != 1 {
			t.Errorf("limits %d and %d: %+v, want limit %d", c.a, c.b, st, c.want)
		}
	}
}

// draining publishes the next table with disk 1 drained, every PG active in its interval, and reports how many PGs, below
// min_live now, disk 1's leaving member would bring back to it.
func (h *dharness) draining() (stopped int) {
	prev, pools := h.table, h.pools()
	pools[0].Disks[0].Drain = true
	h.table, _, _ = Next(&prev, &Inputs{Now: h.ctx.Now, Pools: pools, Moves: 100})
	h.d.View(&h.table, pools)
	p := &h.table.Pools[0]
	for i := range p.PGs {
		e := &p.PGs[i]
		e.Activated = e.Interval
		if n := live(e.Members); n < int(p.MinLive) && n+1 >= int(p.MinLive) && slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == 1 && m.Leaving }) {
			stopped++
		}
	}
	return stopped
}

// A drained disk still serves the PGs that move off it: until they are recovered elsewhere it counts toward their min_live. At its
// flicker limit it stays in use while such a PG cannot serve without it, and one already out comes back to it.
func TestADrainingDiskAtItsFlickerLimitStaysWhereItIsNeeded(t *testing.T) {
	pool := rep3Pool
	pool.Replicas, pool.MinLive = 2, 2
	for _, c := range []struct {
		name     string
		outFirst bool
	}{{"the other member dies, then the limit", false}, {"the limit, then the other member dies", true}} {
		t.Run(c.name, func(t *testing.T) {
			h := newDetector(t, 3, pool, sec)
			h.beats(sec, 2*sec)
			for i := range h.table.Pools[0].PGs {
				e := &h.table.Pools[0].PGs[i]
				e.Activated, e.Recovered = e.Interval, true
			}
			h.draining()
			h.draining()
			w := h.d.watch(1)
			for range DefaultFlickerLimit - 1 {
				w.flickers = append(w.flickers, 2*sec)
			}
			flick := func(at core.Tick, skip ...uint32) {
				h.beats(at, at, append(skip, 1)...)
				h.beat(at, 1, MemberTimeoutAfter, false)
				h.draining()
				h.beats(at+sec, at+sec, skip...)
				h.draining()
			}
			if c.outFirst {
				flick(3 * sec)
				if st := h.d.Flicker(1, h.ctx.Now); !st.Out {
					t.Fatalf("with every other disk up it is %+v, want it out", st)
				}
				h.beats(5*sec, 15*sec, 2)
				h.draining()
			} else {
				h.beats(3*sec, 13*sec, 2)
				if h.draining() != 0 {
					t.Fatal("a PG stopped with disk 1 up")
				}
				flick(14*sec, 2)
			}
			was := h.draining()
			at := h.ctx.Now
			h.beats(at+sec, at+FlapWindow+SlowDiskWindow, 2)
			if n := h.draining(); n != 0 {
				st, _ := h.d.Down(1)
				t.Errorf("%d PGs stopped, and %d still after disk 1 was normal for %d s: %+v, %+v", was, n, (h.ctx.Now-at)/sec, st, h.d.Flicker(1, h.ctx.Now))
			}
		})
	}
}

// A node whose link turned slow, as a port that fell back to 100 Mb/s, makes every disk on it look slow: each is marked down, as it
// slows the writes, but that is no disk's own making, and takes none of them out of use. A drive whose own I/O is slow in one heartbeat
// of ten or more goes out, though the others do not count.
func TestOnlyADisksOwnSlownessIsAFlicker(t *testing.T) {
	for _, c := range []struct {
		name string
		// own is how old the slow disks' own oldest I/O is in one heartbeat of every, normal I/O else.
		own   core.Tick
		every core.Tick
		out   bool
	}{{"the link", 900, 1, false}, {"the link, and a rare slow write", 30_000, 20, false}, {"the drive, in few heartbeats", 30_000, 9, true}} {
		t.Run(c.name, func(t *testing.T) {
			h := newDetector(t, 0, failSlowPool, sec)
			for n := range uint32(8) {
				if _, err := h.rec.Report(n/2, uint64(n), logOf(n+1), ""); err != nil {
					t.Fatal(err)
				}
			}
			h.d = NewDetector(&h.rec, sec, new(uint64))
			h.publish()
			marks := 0
			for at := core.Tick(2 * sec); at < 3*3600*sec; at += sec {
				own := core.Tick(900)
				if at/sec%c.every == 0 {
					own = c.own
				}
				for id := uint32(1); id <= 8; id++ {
					h.beat(at, id, map[bool]core.Tick{true: own}[id <= 2], false)
				}
				var lats []Latency
				for id := uint32(1); id <= 8; id++ {
					l := core.Tick(1000)
					if id <= 2 {
						l = 30_000
					}
					if down, _ := h.down(id); !down {
						lats = append(lats, Latency{Disk: id, Latency: l})
					}
				}
				was := h.d.Changes()
				h.beat(at, 8, 0, false, lats...)
				marks += int(h.d.Changes() - was)
				h.publish()
			}
			if marks < DefaultFlickerLimit {
				t.Fatalf("%d slow marks in 3 hours", marks)
			}
			for id := uint32(1); id <= 2; id++ {
				if st := h.d.Flicker(id, h.ctx.Now); st.Out != c.out || !c.out && st.Count != 0 {
					t.Errorf("slow disk %d: %+v, want it out %v", id, st, c.out)
				}
			}
		})
	}
}

// Flap damping does not hold a draining disk that a PG cannot serve without, though placement has a disk to spare: it refills no
// leaving member.
func TestADampedDrainingDiskIsBackForAPGThatNeedsIt(t *testing.T) {
	pool := rep3Pool
	pool.Replicas, pool.MinLive, pool.FlickerLimit = 2, 2, flickerNever
	h := newDetector(t, 4, pool, sec)
	h.beats(sec, 2*sec)
	for i := range h.table.Pools[0].PGs {
		e := &h.table.Pools[0].PGs[i]
		e.Activated, e.Recovered = e.Interval, true
	}
	h.draining()
	h.draining()
	h.beats(3*sec, 13*sec, 2)
	h.draining()
	at := 14 * sec
	for range FlapCount {
		h.beats(at, at, 1, 2)
		h.beat(at, 1, MemberTimeoutAfter, false)
		if h.draining() == 0 {
			t.Fatal("no PG needs the draining disk")
		}
		h.beats(at+sec, at+sec, 2)
		h.draining()
		at += 2 * sec
	}
	if st, down := h.d.Down(1); down {
		t.Errorf("after %d marks, with PGs stopped without it, the disk is %+v", FlapCount, st)
	}
}

// Out of use, a disk keeps the flickers that took it out, those of its window alone, for as long as it is out.
func TestAnOutDiskKeepsTheFlickersThatTookItOut(t *testing.T) {
	const at = 48 * 3600 * sec
	h := newDetector(t, 3, rep3Pool, at-10*sec)
	h.beats(at-9*sec, at-sec)
	w := h.d.watch(1)
	for k := range DefaultFlickerLimit + 2 {
		w.flickers = append(w.flickers, at-map[bool]core.Tick{true: 30 * 3600, false: 20}[k < 3]*sec)
	}
	h.stall(at)
	for _, now := range []core.Tick{h.ctx.Now, at + 72*3600*sec} {
		if st := h.d.Flicker(1, now); !st.Out || st.Count != DefaultFlickerLimit || st.OutSince != at+sec {
			t.Errorf("%d h after it went out the disk is %+v", (now-at)/3600/sec, st)
		}
	}
}

// A draining disk that turned slow stays up while a PG it has not left yet would go below min_live without it.
func TestASlowDrainingDiskStaysWhereItIsNeeded(t *testing.T) {
	pool := rep3Pool
	pool.Replicas, pool.MinLive = 2, 2
	h := newDetector(t, 3, pool, sec)
	h.beats(sec, 2*sec)
	for i := range h.table.Pools[0].PGs {
		e := &h.table.Pools[0].PGs[i]
		e.Activated, e.Recovered = e.Interval, true
	}
	h.draining()
	h.draining()
	h.beats(3*sec, 13*sec, 2)
	h.draining()
	for at := 14 * sec; at < 90*sec; at += sec {
		h.beat(at, 1, 0, false)
		h.beat(at, 3, 0, false, Latency{Disk: 1, Latency: 30_000}, Latency{Disk: 3, Latency: 1000})
	}
	h.wantUp(1)
	if !slices.Contains(h.d.Slow(), 1) {
		t.Error("the disk is not found slow")
	}
}
