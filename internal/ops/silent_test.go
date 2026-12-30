package ops

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// For node_down_after a stopped node still reads up: safe-to-stop counts neither its copies nor its vote, and names it.
func TestSafeToStopCountsNoUnreadNode(t *testing.T) {
	for _, x := range []struct{ silent, node uint32 }{{1, 2}, {12, 11}} {
		c := newCluster(3)
		c.unread = append(c.unread, x.silent)
		safe(t, c.status(), x.node, false, NodeName(x.silent)+" did not answer")
	}
	c := newCluster(3)
	c.down(3, 0)
	c.unread = append(c.unread, 3)
	if s := c.status().SafeToStop(10); !s.Safe {
		t.Errorf("a node the cluster map has down needs no answer: %q", s.Reasons)
	}
	c = newCluster(3)
	c.unread = append(c.unread, 12)
	safe(t, c.status(), 12, true)
	c = newCluster(3)
	k := c.node(10).Ctl
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Node: 2, Device: 4})
	c.unread = append(c.unread, 2)
	safe(t, c.status(), 1, false, "node-2 did not answer")
}

// A node that does not answer keeps status from Healthy until the control-plane leader is read to have heard from it since: a
// stopped one never reads Healthy, and one only this machine cannot reach does not stay Degraded.
func TestAnUnansweredNodeIsHealthyOnlyOnceTheLeaderHeardItSince(t *testing.T) {
	const s = 1_000_000
	heard := func(age core.Tick) func(*cluster) {
		return func(c *cluster) { c.node(10).Leader.Disks[1].HeardAgeUs = age }
	}
	for name, x := range map[string]struct {
		node    uint32
		ran     core.Tick // how far the leader's clock got since the first read without the node
		set     func(c *cluster)
		healthy bool
	}{
		"just stopped":                            {2, 0, heard(s / 10), false},
		"heard since":                             {2, 2 * s, heard(s / 2), true},
		"last heard before":                       {2, 4 * s, heard(45 * s / 10), false},
		"last heard from what was on its way":     {2, 4 * s, heard(35 * s / 10), false},
		"the leader's machine paused since":       {2, s / 2, heard(s * 6 / 10), false},
		"never heard by a new leader":             {2, 4 * s, func(c *cluster) { c.node(10).Leader.Disks[1].NotHeard = true }, false},
		"a voter, its support not yet run out":    {12, 4 * s, nil, false},
		"a voter that still supports the leader":  {12, 6 * s, nil, true},
		"a voter whose support ran out":           {12, 6 * s, func(c *cluster) { c.node(10).Replicas[0].Followers[1].Live = false }, false},
		"no leader read to say":                   {2, 30 * s, func(c *cluster) { c.unread = append(c.unread, 10) }, false},
		"another disk of the node was heard from": {1, 2 * s, func(c *cluster) { emptyDisk(c); c.node(10).Leader.Disks[0].HeardAgeUs = 4 * s }, true},
	} {
		c := newCluster(3)
		if x.set != nil {
			x.set(c)
		}
		c.unread = append(c.unread, x.node)
		c.node(10).Node.BootUs = 100*s + x.ran
		reads := c.discover(admin(1), admin(2), admin(3), admin(10)).Reads()
		st := Assess(&Input{Cluster: "homelab", At: at, Reads: reads, Unanswered: []Unanswered{{Node: x.node, Leader: 10, Clock: 100 * s}}})
		if (st.State == Healthy) != x.healthy || st.Fires("node_silent") == x.healthy || !strings.Contains(st.Text(), "can't reach "+NodeName(x.node)) {
			t.Errorf("%s: %s, now %+v", name, st.Name, slices.DeleteFunc(st.Now, func(it Item) bool { return it.State == Healthy }))
		}
	}
}

// What the leader heard is compared with its own clock at the first read without the node: a new leader's clock, or one that
// restarted with its machine, starts that over, and a read with no leader keeps it.
func TestANodesSilenceIsTimedByOneLeadersClock(t *testing.T) {
	reads := func(leader uint32, clock core.Tick) []Read {
		f := &Facts{Node: Node{ID: leader, BootUs: clock}, Ctl: &Ctl{}, Leader: &Leader{}, Replicas: []Replica{{ID: 1, Leader: 1, Lease: true}}}
		if leader == 0 {
			f = &Facts{Node: Node{ID: 11}}
		}
		return []Read{{Facts: f}}
	}
	var us []Unanswered
	for i, x := range []struct {
		leader uint32
		clock  core.Tick
		want   Unanswered
	}{
		{0, 0, Unanswered{Node: 2}},
		{10, 50, Unanswered{Node: 2, Leader: 10, Clock: 50}},
		{10, 60, Unanswered{Node: 2, Leader: 10, Clock: 50}},
		{0, 0, Unanswered{Node: 2, Leader: 10, Clock: 50}},
		{11, 900, Unanswered{Node: 2, Leader: 11, Clock: 900}},
		{11, 20, Unanswered{Node: 2, Leader: 11, Clock: 20}},
	} {
		if us = StillUnanswered(us, []uint32{2}, reads(x.leader, x.clock)); !slices.Equal(us, []Unanswered{x.want}) {
			t.Fatalf("read %d: %+v, want %+v", i, us, x.want)
		}
	}
	if us = StillUnanswered(us, nil, reads(11, 30)); len(us) != 0 {
		t.Fatalf("a node that answers is still unanswered: %+v", us)
	}
}

// A node asked late in the first read, after a dead address timed out, may have been heard after the leader's answer and stopped
// before its own: the leader's clock counts from that read's end.
func TestANodeThatStoppedDuringTheFirstReadIsNotHeardSince(t *testing.T) {
	const s = 1_000_000
	c := newCluster(3)
	c.unread = append(c.unread, 2)
	read := func(clock, sent, got, age core.Tick) []Read {
		c.node(10).Node.BootUs, c.node(10).Leader.Disks[1].HeardAgeUs = clock, age
		reads := c.discover(admin(1), admin(2), admin(3), admin(10)).Reads()
		for i := range reads {
			if reads[i].Sent, reads[i].Got = sent, sent; reads[i].Facts == nil {
				reads[i].Got = got
			}
		}
		return reads
	}
	// Node 2 stops 3 s into the first read, which ends at 4 s; the next is at 6 s.
	us := StillUnanswered(nil, []uint32{2}, read(100*s, 0, 4*s, s/10))
	for _, x := range []struct {
		age     core.Tick
		healthy bool
	}{{3 * s, false}, {s / 10, true}} {
		reads := read(106*s, 6*s, 6*s, x.age)
		st := Assess(&Input{Cluster: "homelab", At: at, Reads: reads, Unanswered: StillUnanswered(us, []uint32{2}, reads)})
		if (st.State == Healthy) != x.healthy {
			t.Errorf("last heard %d s before the second read: %s", x.age/s, st.Name)
		}
	}
}

// A node restarted within node_down_after answers again before the leader misses it: a voter with no log to vote from counts
// for no majority, whatever the leader's last heartbeat from before says.
func TestSafeToStopCountsNoVoterThatAnswersWithoutItsLog(t *testing.T) {
	for name, v := range map[string]CtlVoter{"asks": {Asking: true}, "fenced": {Fenced: true}, "format failed": {FormatError: "EIO"}} {
		c := newCluster(3)
		c.node(12).Replicas, c.node(12).Ctl, c.node(12).CtlVoter = nil, nil, &v
		st := c.status()
		if s := st.SafeToStop(11); s.Safe {
			t.Errorf("voter 12 %s: node-11 is safe to stop, status %s", name, st.Name)
		}
		safe(t, st, 12, true)
	}
}

// The same for a metadata group: a storage node that restarted and leads no PG has no replica until its disk recovered.
func TestSafeToStopCountsNoVoterWhoseDiskStillRecovers(t *testing.T) {
	c := newCluster(3)
	tb := &c.node(10).Ctl.Table
	for j := range tb.Pools[0].PGs {
		if g := &tb.Pools[0].PGs[j]; g.Members[0].Disk == 3 {
			g.Members[0], g.Members[1] = g.Members[1], g.Members[0]
			c.node(1).Members = append(c.node(1).Members, Member{Disk: 1, Pool: 1, PG: uint32(j), Interval: 2, Role: "primary", Active: true, State: "recovered"})
		}
	}
	safe(t, c.status(), 2, true)
	c.node(3).Replicas, c.node(3).Disks[0].State, c.node(3).Members = nil, "recovering", nil
	safe(t, c.status(), 2, false, "metadata group 2: stopping node-2 leaves 1 of 3 voters up, no majority")
}
