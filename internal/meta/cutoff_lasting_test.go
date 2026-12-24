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
	// least and most bound the seconds until the dead disk is down by its silence alone, reported those once a primary reports it.
	least, most, reported int
	// away is set where other nodes are silent for so long that their disks go down too.
	away bool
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

func both(a, b func(r *cutRun, l, s int)) func(r *cutRun, l, s int) {
	return func(r *cutRun, l, s int) { a(r, l, s); b(r, l, s) }
}

func silentFor(every, d int, which func(n int) bool) func(r *cutRun, l, s int) {
	return func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return which(n) && s%every < d }
	}
}

var lastingStates = []lasting{
	{name: "nothing else is wrong", voters: 3, nodes: 4, most: 6, reported: 4},
	{name: "the leader's loop stands still 2 s of each 3 s", voters: 3, nodes: 4, at: stall(3, 2), most: 60, reported: 6},
	{name: "the leader's loop stands still 2 s of each 6 s", voters: 3, nodes: 4, at: stall(6, 2), most: 28, reported: 6},
	{name: "the leader's loop stands still 2 s of each 8 s", voters: 3, nodes: 4, at: stall(8, 2), most: 24, reported: 6},
	{name: "the same, every storage node dead", voters: 3, nodes: 4, at: both(stall(8, 2), silentFor(1, 1, func(int) bool { return true })), most: 32, reported: 6, away: true},
	{name: "the leader's loop stands still 2 s of each 10 s", voters: 3, nodes: 4, at: stall(10, 2), most: 24, reported: 6},
	{name: "the leader's loop stands still 2 s of each 12 s", voters: 3, nodes: 4, at: stall(12, 2), most: 12, reported: 6},
	{name: "a lone voter stands still 2 s of each 8 s", voters: 1, nodes: 4, at: stall(8, 2), most: 24, reported: 6},
	{name: "a lone voter stands still 4 s of each 5 s", voters: 1, nodes: 4, at: stall(5, 4), most: 100, reported: 16},
	{name: "the leader's loop stands still 2 s of each 8 s, its boot clock 22.6% fast", voters: 3, nodes: 4, slew: 226, at: stall(8, 2), least: 21, most: 24, reported: 6},
	{name: "the leader's loop stands still 2 s of each 8 s, its boot clock 22.6% slow", voters: 3, nodes: 4, slew: -226, at: stall(8, 2), least: 21, most: 32, reported: 6},
	{name: "the leader's machine is paused 5 s of each 300 s", voters: 3, nodes: 4, at: stall(300, 5), most: 8, reported: 8},
	{name: "one voter dead, the other's link lost 2 s of each 8 s", voters: 3, nodes: 4, at: lostVoter(8, 2), most: 24, reported: 4},
	{name: "one voter dead, the other's link lost 2 s of each 12 s", voters: 3, nodes: 4, at: lostVoter(12, 2), most: 13, reported: 4},
	{name: "one voter dead, the other well", voters: 3, nodes: 4, at: lostVoter(8, 0), most: 6, reported: 4},
	{name: "one voter's link lost 2 s of each 8 s", voters: 3, nodes: 4, most: 6, reported: 4, at: func(r *cutRun, l, s int) {
		o := (l + 1) % 3
		r.pass = func(w *hostWork) bool { return w.from == w.at || w.from != o && w.at != o || s%8 >= 2 }
	}},
	{name: "clocks 22.6% fast, reports each 1.29 s", voters: 3, nodes: 4, period: 1_290_000, slew: 226, most: 6, reported: 4},
	{name: "clocks 22.6% slow", voters: 3, nodes: 4, slew: -226, most: 7, reported: 4},
	{name: "one of 12 nodes at a time restarts for 7 s", voters: 3, nodes: 12, most: 6, reported: 4, away: true, at: func(r *cutRun, _, s int) {
		r.silent = func(n int) bool { return n == 1+s/10%11 && s%10 < 7 }
	}},
	{name: "8 of 12 nodes restart for 3 s of each 8 s", voters: 3, nodes: 12, at: silentFor(8, 3, func(n int) bool { return n >= 4 }), most: 24, reported: 4},
	{name: "the survivor of two is silent 2 s of each 8 s", voters: 3, nodes: 2, at: silentFor(8, 2, func(n int) bool { return n == 1 }), most: 24, reported: 4},
	{name: "the same, a lone voter", voters: 1, nodes: 2, at: silentFor(8, 2, func(n int) bool { return n == 1 }), most: 24, reported: 4},
	{name: "a lone voter, half of six nodes gone for good", voters: 1, nodes: 6, at: silentFor(1, 1, func(n int) bool { return n >= 3 }), most: 14, reported: 4, away: true},
	{name: "a lone voter, four of six nodes gone for good", voters: 1, nodes: 6, at: silentFor(1, 1, func(n int) bool { return n >= 2 }), most: 14, reported: 4, away: true},
}

// run runs x for two minutes from node 0's death, reported tells whether a primary reports its disk each second, and returns how many
// seconds until its disk is down, -1 for never, and how many marks other disks got.
func (x *lasting) run(t *testing.T, reported bool) (took, others int) {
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
	was := map[uint32]bool{}
	first, next := r.controlOf(), r.now
	took = -1
	for s := range 120 {
		if x.at != nil {
			x.at(r, first, s)
		}
		for end := r.now + 1_000_000; r.now < end; r.run(raftshard.TickInterval) {
			if r.now >= next {
				next += period
				r.reports(func(n int) bool { return n == 0 || r.silent(n) })
			}
		}
		c := r.controlOf()
		if c < 0 {
			continue
		}
		if reported && took < 0 {
			var m core.Msg
			if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendMemberTimeout(nil, &chunkstore.MemberTimeout{ID: 1, PG: chunkstore.PGFields{PG: core.PGID{Pool: 1}, Epoch: 1, Interval: 1}, Disk: dead}), core.NoBuf); err != nil {
				t.Fatal(err)
			}
			r.recvAt(c, core.NodeID{Node: 21, Loop: 1}, m)
			r.sent = r.sent[:0]
		}
		r.hs[c].Control().EachDisk(func(d DiskEntry) {
			if d.ID == dead && !d.Up && took < 0 {
				took = s + 1
			} else if d.ID != dead && was[d.ID] && !d.Up {
				others++
			}
			was[d.ID] = d.Up
		})
	}
	return took, others
}

// The leader is cut off itself, or stands still, again and again, or something else is wrong for long, and a storage node dies: its
// disk goes down in time by its silence, sooner once a primary reports it, and no live node's does.
func TestADeadDiskGoesDownInEveryStateThatLasts(t *testing.T) {
	for _, x := range lastingStates {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			for _, reported := range []bool{false, true} {
				least, most := x.least, x.most
				if reported {
					least, most = 0, x.reported
				}
				took, others := x.run(t, reported)
				t.Logf("ROW %s: reported %v: down after %d s, %d marks of other disks", x.name, reported, took, others)
				if took < least || took > most {
					t.Errorf("reported by a primary %v: the dead disk is down after %d s (-1 is never), want %d to %d", reported, took, least, most)
				}
				if others > 0 && !x.away {
					t.Errorf("reported by a primary %v: live nodes' disks were marked down %d times", reported, others)
				}
			}
		})
	}
}
