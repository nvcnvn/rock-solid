package ops

import (
	"strings"
	"testing"
)

// holds fails unless text holds each of want and none of not.
func holds(t *testing.T, what, text string, want []string, not ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("%s says\n%s\nwant it to hold %q", what, text, w)
		}
	}
	for _, n := range not {
		if strings.Contains(text, n) {
			t.Fatalf("%s says\n%s\nwant it not to hold %q", what, text, n)
		}
	}
}

// explainCtl is explain group control-plane of c's status.
func explainCtl(t *testing.T, c *cluster) string {
	t.Helper()
	text, err := c.status().Explain("group", "control-plane")
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// TestStatusFollowsAControlPlaneVoterReplacement: node-12 loses its log and is fenced, first as a
// voter recorded it, then committed; its replacement by node-13 is staged on the leader, then
// committed in the shard map, then applied, each named in status and explain group control-plane.
func TestStatusFollowsAControlPlaneVoterReplacement(t *testing.T) {
	c := newCluster(3)
	k, l, lead := c.node(10).Ctl, c.node(10).Leader, &c.node(10).Replicas[0]
	lead.Voters = []uint64{1, 2, 3}
	*c.node(12) = Facts{Schema: FactsV1, Node: Node{ID: 12, Roles: []string{"control-plane"}}, CtlVoter: &CtlVoter{Asking: true, Fenced: true}}
	holds(t, "status", c.status().Text(), []string{"node-12 lost its control-plane log", "the group has not committed its fence yet"})

	k.VotersFenced = []uint32{12}
	cmd := "rock-solid meta replace-voter -node 12 -with <new node ID>=<host:port> -ctl <voters>"
	holds(t, "status", c.status().Text(), []string{"the group committed its fence: node-12 is fenced: replace it with " + cmd, "control plane: leader under its lease; node-12 is fenced"})

	l.StagedCtl, l.StagedAddr = []Voter{{ID: 1, Node: 10}, {ID: 2, Node: 11}, {ID: 4, Node: 13}}, "10.0.0.13:7100"
	staged := "replacing node-12 with node-13 at 10.0.0.13:7100: staged on the leader, not committed"
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease; " + staged})
	holds(t, "explain", explainCtl(t, c), []string{"voters   " + staged})

	l.StagedCtl, l.StagedAddr = nil, ""
	k.Groups[0].Voters = []Voter{{ID: 1, Node: 10}, {ID: 2, Node: 11}, {ID: 4, Node: 13}}
	k.VoterAddrs = []Host{{Node: 13, Addr: "10.0.0.13:7100", Ctl: true}}
	holds(t, "status", c.status().Text(), []string{"replacing node-12 with node-13 at 10.0.0.13:7100: committed in the shard map; the configuration change that swaps them has not applied"}, "staged")

	lead.Voters = []uint64{1, 2, 4}
	done := "node-12 was replaced: the applied configuration drops it"
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease\n", "the group committed its fence: " + done}, "replacing")
	holds(t, "explain", explainCtl(t, c), []string{"voters   " + done}, "voter    node-12")
}

// TestExplainGroupFollowsARemovedVotersDeletion: node-12, which a plan removed, asks its rounds
// until every record it holds is held elsewhere, makes its deletion durable, and the group
// commits it deleted.
func TestExplainGroupFollowsARemovedVotersDeletion(t *testing.T) {
	c := newCluster(3)
	c.node(10).Replicas[0].Voters = []uint64{1, 2}
	c.node(10).Ctl.Groups[0].Voters = c.node(10).Ctl.Groups[0].Voters[:2]
	cv := &CtlVoter{Removed: true}
	c.node(12).CtlVoter = cv
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease; node-12, removed, waits for the leader to tell it to delete itself"})

	cv.DeletionRound, cv.Answered, cv.Unheld = 2, []uint32{10, 11}, []uint32{199}
	holds(t, "explain", explainCtl(t, c), []string{"voters   node-12, removed, asks round 2, answered by nodes [10 11]: no answer holds its records of nodes [199] yet"}, "voter    node-12")

	cv.Unheld = nil
	holds(t, "explain", explainCtl(t, c), []string{"asks round 2, answered by nodes [10 11], which hold its every record: it deletes itself"})

	cv.DeletionDurable = true
	holds(t, "explain", explainCtl(t, c), []string{"node-12, removed, holds its deletion durable: it tells the voters until an answer holds it deleted; the group has not committed it deleted"})

	c.node(10).Ctl.VotersDeleted = []uint32{12}
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease\n"}, "node-12, removed")
	holds(t, "explain", explainCtl(t, c), []string{"voters   node-12 was deleted: the group committed it"}, "node-12, removed")
}
