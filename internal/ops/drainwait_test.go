package ops

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// What status says of the oldest drain is what ends it: a fence the storage nodes named have not taken, a PG short of
// members, or, the PG being active, the way from the node to it.
func TestStatusSaysWhatEndsAPurgesWait(t *testing.T) {
	flushing := DrainWait{Session: 6, Node: 4, Volume: 3, Inode: 0x2a, ForUs: 89_000_000, Flushing: true, PG: &PGName{Pool: 1}}
	fenced := DrainWait{Session: 6, Volume: 3, Inode: 0x2a, ForUs: 89_000_000, Fenced: true}
	fence := func(c *cluster) {
		k := c.node(10).Ctl
		k.Sessions.Version, k.Sessions.Acked = 5, 4
		k.Sessions.Sessions = append([]SessionEntry{{ID: 6, Node: 4, Incarnation: 1, Fenced: 5}}, k.Sessions.Sessions...)
		c.node(1).Map.Sessions, c.node(2).Map.Sessions = 5, 5
	}
	refuse := func(waits bool) func(*cluster) {
		return func(c *cluster) {
			fence(c)
			c.node(10).Ctl.Sessions.Sessions[0].Fenced = 0
			c.node(10).Leader.Refused = []RefusedEviction{{Session: 6, AskedBy: 2, AgeUs: 4_000_000, Waits: waits}}
		}
	}
	const held = "its session is fenced, and the purge starts once every storage node with a disk up holds the fence"
	for _, c := range []struct {
		name  string
		drain DrainWait
		set   func(*cluster)
		want  string
	}{
		{"a PG short of members", flushing, func(c *cluster) { c.down(2, 5_000_000); c.down(3, 5_000_000) },
			"PG 1.0, which serves none while fewer than min_live of its members are up (1 of 2 now); the purge ends once it is done"},
		{"an active PG", flushing, func(*cluster) {},
			"PG 1.0, which is active, so the fault is on the way there: check that node-4 reaches the PG's primary, node-1 (rock-solid explain node node-4); if it does and the wait goes on, restart the mount's daemon on it, which loses what its programs have not synced"},
		{"a fence one node lacks", fenced, fence, "waits for node-4 (session 6) to drain inode 0x2a of volume 3, for 1m29s: " + held + "; not yet: node-3 (check that it reaches the control-plane leader)"},
		{"a fence, one node not read", fenced, func(c *cluster) { fence(c); c.unread = []uint32{3} }, held + "; not read, so unknown: node-3"},
		{"a fence a down node lacks", fenced, func(c *cluster) { fence(c); c.down(3, 5_000_000) }, held + " \u00b7 purge_stalled"},
		{"an eviction refused while a storage node lacks the table", DrainWait{Session: 6, Node: 4, ForUs: 89_000_000}, refuse(true),
			"the node has not answered; node-2 asked to evict it 4s ago and the control-plane leader refused, as its restarted daemon serves again only once every storage node with a disk up holds the newest session table; not yet: node-3 (check that it reaches the control-plane leader)"},
		{"an eviction refused just after a wait", DrainWait{Session: 6, Node: 4, ForUs: 89_000_000}, refuse(false),
			"the control-plane leader refused, as it had only just let the session serve again; a node that still does not answer is evicted at a later ask"},
		{"a fence the leader's table does not show yet", DrainWait{Session: 6, Node: 4, ForUs: 89_000_000}, fence, held + "; not yet: node-3"},
	} {
		cl := newCluster(1)
		cl.node(1).Replicas[0].Purge = &PurgeFacts{HasTable: true, Running: true, Pending: 1, StalledUs: 90_000_000, Drain: &c.drain}
		c.set(cl)
		if got := cl.status().Text(); !strings.Contains(got, c.want) {
			t.Errorf("%s: status\n%s\nwant it to hold\n%s", c.name, got, c.want)
		}
	}
}

// status names a group's leader that has held its clients' requests for a session table a few seconds, with the
// version it waits for, and says when no newer one exists; a wait of a fetch's round trip shows nothing.
func TestStatusSaysWhichSessionTableALeaderWaitsFor(t *testing.T) {
	for _, c := range []struct {
		name string
		want uint64
		wait core.Tick
		has  uint64
		text string
	}{
		{"a table the control plane has", 7, 12_000_000, 8, "its leader has held clients' requests for 12s until its node has the session table's version 7: check that the node reaches the control-plane leader"},
		{"one it never had", 7, 12_000_000, 2, "the session table's version 7, which the control plane, at version 2, does not have"},
		{"a fetch's round trip", 7, 2_000, 8, ""},
	} {
		cl := newCluster(1)
		cl.node(1).Replicas[0].SessionsWant, cl.node(1).Replicas[0].SessionsWaitUs = c.want, c.wait
		cl.node(10).Ctl.Sessions.Version = c.has
		if got := cl.status().Text(); c.text != "" && !strings.Contains(got, c.text) || c.text == "" && strings.Contains(got, "session table's version") {
			t.Errorf("%s: status\n%s\nwant it to hold %q", c.name, got, c.text)
		}
	}
}
