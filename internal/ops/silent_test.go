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
}

// A node that does not answer keeps status from Healthy until the control-plane leader is read to have heard from it since: a
// stopped one never reads Healthy, and one only this machine cannot reach does not stay Degraded.
func TestAnUnansweredNodeIsHealthyOnlyOnceTheLeaderHeardItSince(t *testing.T) {
	const s = 1_000_000
	for name, x := range map[string]struct {
		node    uint32
		sent    core.Tick // when the leader was read, the node silent since second 10
		set     func(c *cluster)
		healthy bool
	}{
		"just stopped":                            {2, 10 * s, nil, false},
		"heard since":                             {2, 12 * s, nil, true},
		"last heard before":                       {2, 12 * s, func(c *cluster) { c.node(10).Leader.Disks[1].HeardAgeUs = 25 * s / 10 }, false},
		"heard since only by a slow clock":        {2, 12 * s, func(c *cluster) { c.node(10).Leader.Disks[1].HeardAgeUs = 17 * s / 10 }, false},
		"heard in an answer built before":         {2, 12 * s, func(c *cluster) { c.node(10).AgeUs = 2 * s }, false},
		"never heard by a new leader":             {2, 12 * s, func(c *cluster) { c.node(10).Leader.Disks[1].NotHeard = true }, false},
		"a voter, its support not yet run out":    {12, 14 * s, nil, false},
		"a voter that still supports the leader":  {12, 18 * s, nil, true},
		"a voter whose support ran out":           {12, 18 * s, func(c *cluster) { c.node(10).Replicas[0].Followers[1].Live = false }, false},
		"no leader read to say":                   {2, 30 * s, func(c *cluster) { c.unread = append(c.unread, 10) }, false},
		"another disk of the node was heard from": {1, 12 * s, func(c *cluster) { emptyDisk(c); c.node(10).Leader.Disks[0].HeardAgeUs = 4 * s }, true},
	} {
		c := newCluster(3)
		if x.set != nil {
			x.set(c)
		}
		c.unread = append(c.unread, x.node)
		reads := c.discover(admin(1), admin(2), admin(3), admin(10)).Reads()
		for i := range reads {
			reads[i].Sent = x.sent
		}
		st := Assess(&Input{Cluster: "homelab", At: at, Reads: reads, Unanswered: []Unanswered{{Node: x.node, Since: 10 * s}}})
		if (st.State == Healthy) != x.healthy || st.Fires("node_silent") == x.healthy || !strings.Contains(st.Text(), "can't reach "+NodeName(x.node)) {
			t.Errorf("%s: %s, now %+v", name, st.Name, slices.DeleteFunc(st.Now, func(it Item) bool { return it.State == Healthy }))
		}
	}
}
