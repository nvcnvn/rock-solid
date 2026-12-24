package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// lasting is a state of a cluster that lasts or comes back, in which the disk of storage node 0 dies.
type lasting struct {
	name          string
	voters, nodes int
	// period is how often the nodes report, 0 for each second.
	period core.Tick
	// at sets the faults of second s, the leader being voter l.
	at func(r *cutRun, l, s int)
	// slew is how many thousandths the voters' boot clocks run off.
	slew int
	// ends is set where a dead disk must be down within a minute.
	ends bool
}

func stall(every, d int) func(r *cutRun, l, s int) {
	return func(r *cutRun, l, s int) {
		for i := range r.down {
			r.down[i] = false
		}
		r.down[l] = s%every < d
	}
}

// lostVoter has the voter after the leader dead and the link of the last one lose what it carries for d of each every seconds.
func lostVoter(every, d int) func(r *cutRun, l, s int) {
	return func(r *cutRun, l, s int) {
		r.down[(l+1)%len(r.hs)] = true
		r.pass = func(w *hostWork) bool { return w.from == w.at || s%every >= d }
	}
}

func silentFor(every, d int, which func(n int) bool) func(r *cutRun, l, s int) {
	return func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return which(n) && s%every < d }
	}
}

var lastingStates = []lasting{
	{name: "nothing else is wrong", voters: 3, nodes: 4, ends: true},
	{name: "the leader's loop stands still 2 s of each 6 s", voters: 3, nodes: 4, at: stall(6, 2), ends: true},
	{name: "the leader's loop stands still 2 s of each 8 s", voters: 3, nodes: 4, at: stall(8, 2), ends: true},
	{name: "the leader's loop stands still 2 s of each 10 s", voters: 3, nodes: 4, at: stall(10, 2), ends: true},
	{name: "the leader's loop stands still 2 s of each 12 s", voters: 3, nodes: 4, at: stall(12, 2), ends: true},
	{name: "a lone voter stands still 2 s of each 8 s", voters: 1, nodes: 4, at: stall(8, 2), ends: true},
	{name: "the leader's machine is paused 5 s of each 300 s", voters: 3, nodes: 4, at: stall(300, 5), ends: true},
	{name: "one voter dead, the other's link lost 2 s of each 8 s", voters: 3, nodes: 4, at: lostVoter(8, 2), ends: true},
	{name: "one voter dead, the other's link lost 2 s of each 12 s", voters: 3, nodes: 4, at: lostVoter(12, 2), ends: true},
	{name: "one voter dead, the other well", voters: 3, nodes: 4, at: lostVoter(8, 0), ends: true},
	{name: "one voter's link lost 2 s of each 8 s", voters: 3, nodes: 4, ends: true, at: func(r *cutRun, l, s int) {
		o := (l + 1) % 3
		r.pass = func(w *hostWork) bool { return w.from == w.at || w.from != o && w.at != o || s%8 >= 2 }
	}},
	{name: "clocks 22.6% fast, reports each 1.29 s", voters: 3, nodes: 4, period: 1_290_000, slew: 226, ends: true},
	{name: "clocks 22.6% slow", voters: 3, nodes: 4, slew: -226, ends: true},
	{name: "one of 12 nodes at a time restarts for 7 s", voters: 3, nodes: 12, ends: true, at: func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return n == 1+s/10%11 && s%10 < 7 }
	}},
	{name: "8 of 12 nodes restart for 3 s of each 8 s", voters: 3, nodes: 12, at: silentFor(8, 3, func(n int) bool { return n >= 4 }), ends: true},
	{name: "the survivor of two is silent 2 s of each 8 s", voters: 3, nodes: 2, at: silentFor(8, 2, func(n int) bool { return n == 1 }), ends: true},
	{name: "the same, a lone voter", voters: 1, nodes: 2, at: silentFor(8, 2, func(n int) bool { return n == 1 }), ends: true},
	{name: "a lone voter, half of six nodes gone for good", voters: 1, nodes: 6, ends: true, at: func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return n >= 3 }
	}},
	{name: "a lone voter, four of six nodes gone for good", voters: 1, nodes: 6, ends: true, at: func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return n >= 2 }
	}},
}

// tenMinutes runs x for ten minutes from node 0's death, reported tells whether a primary reports its disk each second, and returns how many
// seconds until its disk is down, -1 for never, how many of them status named it as kept up, and how many marks live disks got.
func (x *lasting) tenMinutes(t *testing.T, reported bool) (took, told, live, leaders int) {
	r := newCutRun(t, x.voters, x.nodes)
	if x.slew != 0 {
		from := r.now
		r.bootOf = func(int) core.Tick { return r.now + (r.now-from)*core.Tick(1000+x.slew)/1000 - (r.now - from) }
	}
	period := x.period
	if period == 0 {
		period = 1_000_000
	}
	var dead uint32
	r.hs[r.controlOf()].Control().EachDisk(func(d DiskEntry) {
		if d.Node == 20 {
			dead = d.ID
		}
	})
	l, was, took := r.controlOf(), map[uint32]bool{}, -1
	first := l
	next := r.now
	for s := 0; s < 600; s++ {
		if x.at != nil {
			x.at(r, first, s)
		}
		for end := r.now + 1_000_000; r.now < end; r.run(raftshard.TickInterval) {
			if r.now < next {
				continue
			}
			next += period
			r.reports(func(n int) bool { return n == 0 || r.silent(n) })
		}
		c := r.controlOf()
		if c < 0 {
			continue
		}
		if c != l {
			l, was = c, map[uint32]bool{}
			leaders++
		}
		boot := r.now
		if r.bootOf != nil {
			boot = r.bootOf(c)
		}
		if reported && took < 0 {
			var m core.Msg
			if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendMemberTimeout(nil, &chunkstore.MemberTimeout{ID: 1, PG: chunkstore.PGFields{PG: core.PGID{Pool: 1}, Epoch: 1, Interval: 1}, Disk: dead}), core.NoBuf); err != nil {
				t.Fatal(err)
			}
			r.recvAt(c, core.NodeID{Node: 21, Loop: 1}, m)
			r.sent = r.sent[:0]
		}
		ctl := r.hs[c].Control()
		ctl.EachDisk(func(d DiskEntry) {
			if d.ID == dead {
				if !d.Up && took < 0 {
					took = s + 1
				}
				if ctl.Detector().Doubted(d.ID, boot) {
					told++
				}
			} else if was[d.ID] && !d.Up {
				live++
			}
			was[d.ID] = d.Up
		})
	}
	return took, told, live, leaders
}

// A dead disk goes down in time in every state that lasts or comes back for ten minutes, by its silence or by its primary's report.
func TestADeadDiskGoesDownInEveryStateThatLasts(t *testing.T) {
	for _, x := range lastingStates {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			for _, reported := range []bool{false, true} {
				took, told, live, leaders := x.tenMinutes(t, reported)
				t.Logf("ROW %s: primary reports it %v: down after %d s, named by status in %d s, %d marks of other disks, %d new leaders", x.name, reported, took, told, live, leaders)
				if x.ends && (took < 0 || took > 60) {
					t.Errorf("primary reports it %v: the dead disk is down after %d s (-1 is never in 600 s), want 60 at most", reported, took)
				}
			}
		})
	}
}

// Of two storage nodes one shares the leader's machine, so the leader hears half of them through a stop of the network of 3 s, and only
// the voters tell it that it was cut off: it keeps the other's disk up though that node is back 7 s after it began.
func TestTheVotersAloneTellALeaderOfItsCut(t *testing.T) {
	r := newCutRun(t, 3, 2)
	s := 0
	r.silent = func(n int) bool { return n == 1 && s < 7 }
	for ; s < 20; s++ {
		r.pass = nil
		if s < 3 {
			r.pass = func(w *hostWork) bool { return w.from == w.at }
		}
		r.second()
		if up := r.up(); len(up) != 2 {
			t.Fatalf("%d s after the network stopped only the disks of nodes %v are up", s+1, up)
		}
	}
}
