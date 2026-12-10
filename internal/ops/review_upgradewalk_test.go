package ops

import "testing"

// Review upgradewalk, follow-up: a node whose loop did not answer in time lists none of that
// loop's members, so its PGs keep the leader's report rather than read peering, else a busy loop
// would flap a healthy cluster's PGs to Degraded.
func TestAPrimaryWithALoopUnansweredKeepsTheLeadersReport(t *testing.T) {
	c := newCluster(1)
	c.node(2).Members, c.node(2).Unanswered = nil, []uint32{1}
	for _, p := range c.status().PGs {
		if p.Members[0].Node == 2 && (p.State == "peering" || p.From != "leader") {
			t.Fatalf("PG %d.%d, its primary's loop unanswered, reads %s from %q", p.Pool, p.PG, p.State, p.From)
		}
	}
}
