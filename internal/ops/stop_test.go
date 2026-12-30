package ops

import (
	"strings"
	"testing"
)

// safe asks st whether node may stop and fails t unless the answer is want with a reason holding each of why.
func safe(t *testing.T, st *Status, node uint32, want bool, why ...string) {
	t.Helper()
	s := st.SafeToStop(node)
	if s.Safe != want || s.Safe != (len(s.Reasons) == 0) {
		t.Fatalf("node %d: safe %v, want %v: %q\n%s", node, s.Safe, want, s.Reasons, st.Text())
	}
	for _, w := range why {
		if !strings.Contains(strings.Join(s.Reasons, "\n"), w) {
			t.Fatalf("node %d: reasons %q lack %q", node, s.Reasons, w)
		}
	}
}

func TestSafeToStopYes(t *testing.T) {
	st := newCluster(3).status()
	for _, n := range []uint32{1, 2, 3, 10, 11, 12} {
		safe(t, st, n, true)
	}
}

// A node whose member is a PG's only clean one, the others still recovering, is no.
func TestSafeToStopLastCleanCopy(t *testing.T) {
	c := newCluster(3)
	c.short(0, 1)
	c.short(0, 2)
	st := c.status()
	safe(t, st, 1, false, "PG 1.0: node-1 holds its last clean copy")
	safe(t, st, 2, true)
}

// A stop that leaves a metadata group without a majority of up voters is no, counted over each half
// of a replacement under way that the group's leader reports; the control-plane group's likewise.
func TestSafeToStopGroupMajority(t *testing.T) {
	c := newCluster(3)
	c.down(3, 0)
	st := c.status()
	safe(t, st, 1, false, "metadata group 2: stopping node-1 leaves 1 of 3 voters up, no majority")

	c = newCluster(3)
	r := &c.node(1).Replicas[0]
	r.Incoming, r.Outgoing = []uint64{1, 2, 4}, []uint64{1, 2, 3}
	st = c.status()
	safe(t, st, 2, false, "metadata group 2: stopping node-2 leaves 1 of 3 voters up, no majority")
	safe(t, st, 3, true)

	c = newCluster(3)
	c.unread = append(c.unread, 12)
	c.node(10).Replicas[0].Followers[1].Live = false
	safe(t, c.status(), 11, false, "control-plane group: stopping node-11 leaves 1 of 3 voters up, no majority")
}

// A PG left below min_live, which only stops taking writes while the node is away, is no reason.
func TestSafeToStopIgnoresAPGThatOnlyStops(t *testing.T) {
	c := newCluster(3)
	c.node(10).Ctl.Table.Pools[0].MinLive = 3
	safe(t, c.status(), 1, true)
}

// What the collector cannot read answers no and says so: a PG whose primary and leader are unread,
// and the metadata groups when no control-plane voter answered.
func TestSafeToStopUnknownIsNo(t *testing.T) {
	c := newCluster(3)
	c.unread = append(c.unread, 1)
	c.node(10).Leader.PGs = c.node(10).Leader.PGs[1:]
	safe(t, c.status(), 2, false, "PG 1.0: its copies are unknown")

	c = newCluster(3)
	c.unread = append(c.unread, 10, 11, 12)
	safe(t, c.status(), 1, false, "no control-plane voter was read that can read the control record")
	safe(t, c.status(), 99, false, "node-99 is no node of the cluster")
}

// With no control-plane leader the answer comes from the voters' and the primaries' facts.
func TestSafeToStopNeedsNoLeader(t *testing.T) {
	c := newCluster(3)
	c.node(10).Replicas[0].Lease, c.node(10).Leader = false, nil
	st := c.status()
	if st.Map.From != "voter" {
		t.Fatalf("map from %q", st.Map.From)
	}
	safe(t, st, 1, true)
	safe(t, st, 10, true)
}

// A voter whose node the collector could not read is not counted up, however the disk record,
// which lags the detector and freezes without a leader, still marks its disk: group 2's leader on
// node 1 reports replica 3 not live, node 3 answers nothing, and stopping node 1 leaves node 2's
// voter alone.
func TestSafeToStopCountsAnUnreadVoterDown(t *testing.T) {
	c := newCluster(3)
	c.unread = append(c.unread, 3)
	c.node(1).Replicas[0].Followers = []Follower{{ID: 2, Match: 10, Live: true}, {ID: 3, Match: 4, Live: false}}
	safe(t, c.status(), 1, false, "metadata group 2")
}

// With the group's leader unread, a voter is counted up only where its replica was read: the
// record alone, which lags the detector, is no yes. Node 1 (group 2's leader) and node 3 answer
// nothing, and stopping node 2 may leave group 2 with neither of the others.
func TestSafeToStopCountsUnreadVotersDownWithoutTheirLeader(t *testing.T) {
	c := newCluster(3)
	c.unread = append(c.unread, 1, 3)
	safe(t, c.status(), 2, false, "metadata group 2")
}

// The page "Two copies differ" has the operator delete the halted voter's disk: explain group names that voter, and
// safe-to-stop says yes for it alone, and for none once another voter is down.
func TestAHaltedVoterIsToldFromTheOthers(t *testing.T) {
	c := newCluster(3)
	c.halt(12, "a replica comparison")
	st := c.status()
	s, err := st.Explain("group", "control-plane")
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.Lines(s) {
		if strings.HasPrefix(l, "voter ") && strings.Contains(l, "halted") != strings.Contains(l, "node-12") {
			t.Errorf("explain group: %s", l)
		}
	}
	safe(t, st, 12, true)
	safe(t, st, 11, false, "no majority")
	safe(t, st, 10, false, "no majority")
	c.unread = append(c.unread, 11)
	c.node(10).Replicas[0].Followers[0].Live = false
	safe(t, c.status(), 12, false, "no majority")
}
