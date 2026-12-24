package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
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

// Nodes die while the leader is in touch with the other voters: their disks go down within node_down_after and a heartbeat,
// also when they are half of the storage nodes. When they are more than half it cannot tell their death from a cut
// of its own link at first, but it does not wait for ever.
func TestALeaderThatWasNotCutOffMarksDeadNodesDownInTime(t *testing.T) {
	const soon, doubted = 6, 15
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
		_, left, ok := c.CutOff(lease.Time{Boot: r.now, Raw: r.now})
		c.EachDisk(func(d DiskEntry) {
			if c.Detector().Doubted(d.ID, r.now) {
				doubted++
			}
		})
		if ok != (left > 0) || doubted > 0 && !ok {
			t.Fatalf("%d silent disks kept up, cut off lately %v, %d us left", doubted, ok, left)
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
