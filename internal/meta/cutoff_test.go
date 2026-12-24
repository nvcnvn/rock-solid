package meta

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"go.etcd.io/raft/v3/raftpb"
)

// cutRun is a control-plane group and storage nodes of one disk each, which report to every voter each second.
type cutRun struct {
	*hostRun
	nodes int
	// silent are the storage nodes that say nothing now.
	silent func(node int) bool
}

func newCutRun(t *testing.T, voters, nodes int) *cutRun {
	r := &cutRun{hostRun: newHostGroup(t, voters), nodes: nodes}
	r.renewing, r.silent = true, func(int) bool { return false }
	r.leader()
	for range 10 {
		r.second()
	}
	if up := r.up(); len(up) != nodes {
		t.Fatalf("%d of %d disks are up before anything happened", len(up), nodes)
	}
	return r
}

// second has each node that is not silent report to every voter it reaches and runs a second.
func (r *cutRun) second() {
	r.t.Helper()
	r.reports(r.silent)
	for range core.Tick(1_000_000) / raftshard.TickInterval {
		r.run(raftshard.TickInterval)
	}
}

// reports has each node that is not silent report once to every voter it reaches.
func (r *cutRun) reports(silent func(node int) bool) {
	r.t.Helper()
	for n := range r.nodes {
		if silent(n) {
			continue
		}
		at := core.NodeID{Node: 20 + uint32(n), Loop: 1}
		for i := range r.hs {
			if r.down[i] {
				continue
			}
			var m, beat core.Msg
			nr := NodeReport{Node: at.Node, Opened: []OpenedDisk{{Device: uint64(at.Node), Log: uint64(at.Node), Loop: 1, Blocks: 1 << 20}}}
			if err := EncodeNodeReport(r.pool, hostGroup, &nr, &m); err != nil {
				r.t.Fatal(err)
			}
			if err := chunkstore.Attach(r.pool, &beat, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: uint64(at.Node)}}}), core.NoBuf); err != nil {
				r.t.Fatal(err)
			}
			r.recvAt(i, at, m)
			r.recvAt(i, at, beat)
			r.dropDisks()
		}
	}
}

// up are the storage nodes whose disk the leader's record has up, all of them while nobody leads.
func (r *cutRun) up() (nodes []int) {
	l := r.controlOf()
	if l < 0 {
		for n := range r.nodes {
			nodes = append(nodes, n)
		}
		return nodes
	}
	r.hs[l].Control().EachDisk(func(d DiskEntry) {
		if d.Up {
			nodes = append(nodes, int(d.Node)-20)
		}
	})
	return nodes
}

// The whole network stops for some seconds, as a switch that fails over does, and the nodes come back seconds apart. The leader
// keeps the lead and marks none of their disks down, as they all live: it was cut off itself. So does a lone voter.
func TestALeaderThatWasCutOffItselfMarksNoLiveDiskDown(t *testing.T) {
	for _, voters := range []int{1, 3} {
		for stop := 3; stop <= 6; stop++ {
			r := newCutRun(t, voters, 4)
			led, s := r.controlOf(), 0
			r.silent = func(n int) bool { return s < stop+n }
			for ; s < 25; s++ {
				r.pass = nil
				if s < stop {
					r.pass = func(w *hostWork) bool { return false }
				}
				r.second()
				if up := r.up(); len(up) != r.nodes {
					t.Fatalf("%d voters, network stopped for %d s: %d s after it stopped only the disks of nodes %v are up", voters, stop, s+1, up)
				}
			}
			t.Logf("%d voters, network stopped for %d s: the leader was voter %d, is %d", voters, stop, led+1, r.controlOf()+1)
		}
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

// untilBack runs r with node 0 silent until just before the leader's wait for it after the leader's last cut ends on the slower of its
// clocks, which is how late a live node may be back, and on with node 0 heard, and fails if any disk goes down.
func (r *cutRun) untilBack(what string) {
	r.t.Helper()
	waited := func() core.Tick {
		h := r.hs[r.controlOf()]
		boot := r.now
		if r.bootOf != nil {
			boot = r.bootOf(0)
		}
		return min(boot-h.cut.last.Boot, r.now-h.cut.last.Raw)
	}
	for i, back := 0, 0; back < 30; i++ {
		away := waited() < MoveAfter+700_000
		if !away {
			back++
		}
		if i%10 == 0 || back == 1 {
			r.reports(func(n int) bool { return n == 0 && away })
		}
		r.run(StepInterval)
		if up := r.up(); len(up) != r.nodes {
			r.t.Fatalf("%s: %d ms after the cut only the disks of nodes %v are up", what, waited()/1000, up)
		}
	}
}

// A live node may be back only as the leader's wait after its own cut ends, whichever of the leader's clocks runs slow.
func TestALeaderCutOffItselfWaitsForTheLastLiveNodeOnBothClocks(t *testing.T) {
	for _, slew := range []int{0, 226, -226} {
		r := newCutRun(t, 3, 4)
		from := r.now
		r.bootOf = func(int) core.Tick { return from + (r.now-from)*core.Tick(1000+slew)/1000 }
		l := r.controlOf()
		r.silent = func(n int) bool { return n == 0 }
		r.down[l] = true
		for range 3 {
			r.second()
		}
		r.down[l] = false
		r.run(StepInterval)
		if r.controlOf() != l {
			t.Fatal("the leader lost the lead in a stop of 3 s")
		}
		r.untilBack(fmt.Sprintf("the boot clock %d thousandths off", slew))
	}
}

// A voter is cut off itself just before it takes the lead. A live node's last words, sent before its connection died in the cut, reach it
// after: they are no reason to take the node for dead sooner.
func TestANewLeaderCutOffJustBeforeItLedWaitsAsLong(t *testing.T) {
	r := newCutRun(t, 3, 4)
	old := r.controlOf()
	r.down[old] = true
	r.pass = func(w *hostWork) bool { return w.from == w.at }
	r.silent = func(int) bool { return true }
	for range 4 {
		r.second()
	}
	r.pass, r.silent = nil, func(n int) bool { return n == 0 }
	for range 10 * int(1_000_000/StepInterval) {
		if r.controlOf() >= 0 {
			break
		}
		if r.now%1_000_000 == 0 {
			r.reports(r.silent)
		}
		r.run(StepInterval)
	}
	l := r.controlOf()
	if l < 0 || l == old {
		t.Fatalf("voter %d leads 10 s after the old leader %d died", l, old)
	}
	if ago := r.now - r.hs[l].cut.last.Boot; ago > 3_000_000 {
		t.Fatalf("the new leader was cut off %d ms before it led, too long for this test", ago/1000)
	}
	r.reports(func(int) bool { return false })
	r.untilBack("a new leader")
}

// A voter forgets nodes that fell silent long ago: having most of them gone for good is no cut of its own once it takes the lead.
func TestAVoterForgetsNodesLongGoneWhenItTakesTheLead(t *testing.T) {
	r := newCutRun(t, 3, 4)
	r.silent = func(n int) bool { return n > 0 }
	for range 20 {
		r.second()
	}
	old := r.controlOf()
	r.down[old] = true
	for i := 0; r.controlOf() < 0; i++ {
		if i == 10 {
			t.Fatal("no voter leads 10 s after the leader died")
		}
		r.second()
	}
	if ago := r.now - r.hs[r.controlOf()].cut.last.Boot; ago < doubtFor {
		t.Errorf("the new leader takes itself as cut off %d ms ago", ago/1000)
	}
}

// While a change of the voters is under way, a leader needs a majority of the old ones and of the new ones: one that hears a
// majority of either alone was cut off itself.
func TestALeaderIsCutOffFromEitherHalfOfAJointConfiguration(t *testing.T) {
	a, b := []uint64{1, 2, 3}, []uint64{1, 4, 5}
	for _, cs := range []raftpb.ConfState{{Voters: a, VotersOutgoing: b}, {Voters: b, VotersOutgoing: a}} {
		r := newHostGroupWith(t, 5, ctlLogConfig(), func(r *hostRun) { r.boot = cs })
		r.renewing = true
		r.leader()
		r.run(3_000_000)
		l := r.controlOf()
		if l < 0 {
			t.Fatal("no voter leads")
		}
		cut := func() bool { return r.now-r.hs[l].cut.last.Boot < 1_000_000 }
		if cut() {
			t.Fatal("the leader takes itself as cut off with every voter heard")
		}
		lost := []int{3, 4}
		if slices.Contains(lost, l) {
			lost = []int{1, 2}
		}
		r.down[lost[0]], r.down[lost[1]] = true, true
		r.run(3_000_000)
		if !cut() {
			t.Errorf("voters %v, outgoing %v: with voters %v and %v silent, leader %d does not take itself as cut off",
				cs.Voters, cs.VotersOutgoing, lost[0]+1, lost[1]+1, l+1)
		}
	}
}

// Nodes die while the leader is in touch with the other voters: their disks go down within node_down_after and a heartbeat,
// also when they are half of the storage nodes. When they are more than half it cannot tell their death from a cut
// of its own link at first, but it does not wait for ever.
func TestALeaderThatWasNotCutOffMarksDeadNodesDownInTime(t *testing.T) {
	const soon, doubted = 6, 14
	for _, c := range []struct {
		name                  string
		voters, nodes, die, s int
		leader                bool
	}{
		{"one of two", 3, 2, 1, soon, false},
		{"one of two, one voter", 1, 2, 1, soon, false},
		{"one of three", 3, 3, 1, soon, false},
		{"two of four", 3, 4, 2, soon, false},
		{"one of two and the leader", 3, 2, 1, soon + 1, true},
		{"two of four and the leader", 3, 4, 2, soon + 1, true},
		{"three of four", 3, 4, 3, doubted, false},
		{"all", 3, 3, 3, doubted, false},
		{"all, one voter", 1, 3, 3, doubted, false},
	} {
		r := newCutRun(t, c.voters, c.nodes)
		r.silent = func(n int) bool { return n < c.die }
		if c.leader {
			r.down[r.controlOf()] = true
		}
		took := 0
		for took < 30 && (len(r.up()) != c.nodes-c.die || r.controlOf() < 0) {
			r.second()
			took++
		}
		if up := r.up(); took > c.s || slices.ContainsFunc(up, func(n int) bool { return n < c.die }) {
			t.Errorf("%s dies: %d s later the disks of nodes %v are up, want the dead ones' down within %d s", c.name, took, up, c.s)
		}
	}
}

// While the leader keeps a silent disk up as it was cut off itself, it says so, and for how long yet.
func TestALeaderSaysThatItWasCutOffItself(t *testing.T) {
	r := newCutRun(t, 3, 4)
	told := func() (doubted int) {
		c := r.hs[r.controlOf()].Control()
		co, ok := c.CutOff(lease.Time{Boot: r.now, Raw: r.now})
		c.EachDisk(func(d DiskEntry) {
			if c.Detector().Doubted(d.ID, r.now) {
				doubted++
			}
		})
		if ok != (co.Left > 0) || doubted > 0 && !ok {
			t.Fatalf("%d silent disks kept up, cut off lately %v, %d us left", doubted, ok, co.Left)
		}
		return doubted
	}
	if n := told(); n != 0 {
		t.Fatalf("%d silent disks with every node heard", n)
	}
	r.silent = func(n int) bool { return n > 0 }
	for range 6 {
		r.second()
	}
	if n := told(); n != 3 {
		t.Fatalf("three of four nodes silent for 6 s: %d disks kept up in doubt", n)
	}
	r.silent = func(int) bool { return false }
	r.second()
	if n := told(); n != 0 {
		t.Fatalf("%d silent disks once every node is heard again", n)
	}
}

// Cuts that come back within a minute are one state: the leader says so from the second on, without a gap though every node is back
// between them, and stops a minute after the last. A cut more than a minute later stands alone.
func TestALeaderSaysThatItsCutsComeBack(t *testing.T) {
	r := newCutRun(t, 3, 4)
	l, s := r.controlOf(), 0
	told := func() (CutOff, bool) { return r.hs[l].Control().CutOff(lease.Time{Boot: r.now, Raw: r.now}) }
	run := func(seconds int, stops func() bool, check func(co CutOff, ok bool) bool) {
		t.Helper()
		for range seconds {
			r.down[l] = stops()
			r.second()
			s++
			if r.down[l] {
				continue
			}
			if co, ok := told(); !check(co, ok) {
				t.Fatalf("%d s in the leader says %v %+v", s, ok, co)
			}
		}
	}
	never := func() bool { return false }
	stopped := func() func() bool {
		n := 0
		return func() bool { n++; return n <= 3 }
	}
	single := func(co CutOff, ok bool) bool { return co.Again == 0 && ok == (co.Left > 0) }
	run(55, stopped(), single)
	from := s - 55
	since := func(co CutOff, ok bool) bool {
		sec := int(co.Again / 1_000_000)
		return ok && sec >= s-from-5 && sec <= s-from
	}
	for range 5 {
		run(40, stopped(), since)
	}
	run(20, never, since)
	run(10, never, func(CutOff, bool) bool { return true })
	run(5, never, func(_ CutOff, ok bool) bool { return !ok })
	run(20, stopped(), single)
}

// A disk that stays silent is named without a gap while the leader stands still again and again, until it is down.
func TestASilentDiskIsNamedThroughoutTheLeadersStops(t *testing.T) {
	r := newCutRun(t, 3, 4)
	l, stops := r.controlOf(), stall(8, 3)
	named := 0
	for step := 0; len(r.up()) == r.nodes; step++ {
		s := step / 10
		if s > 60 {
			t.Fatal("the dead disk is up after a minute")
		}
		if stops(r, l, s); step%10 == 0 {
			r.reports(func(n int) bool { return n == 0 })
		}
		if r.run(StepInterval); r.down[l] || step%10 == 0 {
			continue
		}
		r.hs[l].Control().EachDisk(func(d DiskEntry) {
			det := r.hs[l].Control().Detector()
			if m, _ := det.Mark(d.ID); d.Node != 20 || m != chunkstore.MarkUp {
				return
			}
			if det.Doubted(d.ID, r.now) {
				named++
			} else if named > 0 && s > 10 {
				t.Errorf("%d.%d s in the silent disk is no longer named", s, step%10)
			}
		})
	}
	if named < 80 {
		t.Errorf("the silent disk was named for %d.%d s", named/10, named%10)
	}
}
