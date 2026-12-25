package ops

import (
	"slices"
	"strings"
	"testing"
)

// A peering primary names the members it waits on and how often it asked them: in #22, node-2's
// peering of PG 1.0 asked node-3 eight times, and only a support bundle's rings.trace showed it.
// Below min_live the primary asks nobody: explain pg says how many members are up, not that all have answered.
// A peering primary waiting on a member whose log is full says so in status and explain pg, its
// text and its document, and
// explain disk shows that log's room: in logroom2 one disk that could not log a missing list held
// up the peering of every PG it was a member of, and only the code showed why.
// A link's last close says why, in lossy_link and in explain node: in #22 node-2's link to node-3
// broke every second with no syscall error, closed by node-3's driver for want of a buffer.
func TestALinkSaysWhyItLastClosed(t *testing.T) {
	c := newCluster(1)
	c.node(2).Links = []Link{{Node: 3, LostHour: 30, LastClose: "peer_closed", LastCloseAgeUs: 2_000_000}}
	c.node(3).Links = []Link{{Node: 2, LastClose: "no_buffer", LastCloseAgeUs: 2_000_000}}
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "lossy_link" })
	if i < 0 || st.Now[i].Text != "the link from node-2 to node-3 broke 30 times in the last hour, last closed 2s ago: peer_closed" {
		t.Fatalf("items %+v", st.Now)
	}
	if s, err := st.Explain("node", "node-3"); err != nil || !strings.Contains(s, "\nlink     to node-2: last closed 2s ago: no_buffer\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// A link held for a pool buffer says so in explain node, with its longest hold across the node's
// loops and the bytes they all keep waiting: in #28 a short pool closed node-3's link where a hold
// would have kept it, and only a debugger showed a link or a recovery's image waiting on a pool.
func TestALinkHeldForABufferSaysHowLongAndWhatWaits(t *testing.T) {
	c := newCluster(1)
	f := c.node(2)
	f.Add(&Facts{Links: []Link{{Node: 3, HeldUs: 3_200_000, HeldBytes: 600 << 10, HeldReserveBytes: 256 << 10}}})
	f.Add(&Facts{Links: []Link{{Node: 3, HeldUs: 1_000_000, HeldBytes: 553 << 10, HeldReserveBytes: 256 << 10}}})
	if s, err := c.status().Explain("node", "node-2"); err != nil || !strings.Contains(s, "\nlink     to node-3: held 3.2s for a buffer, 1.1 MiB waiting, 0.5 MiB of it a recovery's image\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// lossy_link forgets one partition's breaks once the link has held linkHeld: in #29's soak a 10 s
// partition kept it raised for the hour after the link healed. A link that breaks every second
// stays raised.
func TestALossyLinkClearsOnceTheLinkHolds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		link  Link
		fires bool
	}{
		{"broke twice in a partition, held two minutes since", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 120_000_000, LastClose: "timeout", LastCloseAgeUs: 120_000_000}, false},
		{"held ten minutes, then closed for a limit of its own", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 600_000_000, LastClose: "no_buffer", LastCloseAgeUs: 1_000_000}, false},
		{"held ten minutes, its close evicted", Link{Node: 2, LostHour: 2, LastBreakAgeUs: 600_000_000}, false},
		{"breaks every second", Link{Node: 2, LostHour: 60, LastBreakAgeUs: 1_000_000, LastClose: "peer_closed", LastCloseAgeUs: 1_000_000}, true},
	} {
		c := newCluster(1)
		loopsSaw(c.node(1), tc.link)
		if st := c.status(); st.Fires("lossy_link") != tc.fires {
			t.Errorf("%s: lossy_link fires %v, want %v: %+v", tc.name, st.Fires("lossy_link"), tc.fires, st.Now)
		}
	}
}
