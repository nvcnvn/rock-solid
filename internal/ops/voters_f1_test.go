package ops

import "testing"

// TestStatusDoesNotOfferASecondReplacementWhileOneIsInProgress: of five voters, node-12 and
// node-13 are fenced; node-12's replacement by node-15 is staged. replace-voter refuses node-13
// while the group's configuration changes, so status must not tell the operator to run it.
func TestStatusDoesNotOfferASecondReplacementWhileOneIsInProgress(t *testing.T) {
	c := newCluster(5)
	k, l := c.node(10).Ctl, c.node(10).Leader
	k.VotersFenced = []uint32{12, 13}
	l.StagedCtl, l.StagedAddr = []Voter{{ID: 1, Node: 10}, {ID: 2, Node: 11}, {ID: 4, Node: 13}, {ID: 5, Node: 14}, {ID: 6, Node: 15}}, "10.0.0.15:7100"
	holds(t, "status", c.status().Text(), []string{"replacing node-12 with node-15"}, "replace it with rock-solid meta replace-voter -node 13")
}
