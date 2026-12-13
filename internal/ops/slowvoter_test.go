package ops

import (
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// leaderless is newCluster(3) with no control-plane voter naming a leader, node 11's disk file
// taking slowUs to make a round durable, node 12's a fast disk's 4 ms, and storage node 1's
// metadata replica, no control-plane voter, 9 s.
func leaderless(slowUs int64) *cluster {
	c := newCluster(3)
	for _, f := range c.facts[:3] {
		f.Replicas[0].Leader, f.Replicas[0].Lease, f.Leader = 0, false, nil
	}
	c.node(11).Node.Flags = []Flag{{Name: "disk", Value: "/var/lib/rock-solid/ctl.log"}}
	c.node(11).Replicas[0].SlowestRoundUs = core.Tick(slowUs)
	c.node(12).Replicas[0].SlowestRoundUs = 4_000
	c.node(1).Replicas[0].SlowestRoundUs = 9_000_000
	return c
}

// A failover past its budget names the control-plane voter whose disk syncs slowly, in status's
// control-plane row and the no-leader diff row, and names none while every voter's rounds are fast.
func TestAFailoverPastItsBudgetNamesTheSlowVoterDisk(t *testing.T) {
	const named = "node-11's control-plane voter took 2.4s to make a round durable on its disk file /var/lib/rock-solid/ctl.log"
	for _, tc := range []struct {
		slowUs int64
		named  bool
	}{{2_400_000, true}, {SlowRound.Microseconds(), false}} {
		c := leaderless(tc.slowUs)
		c.noLead = Failover + time.Second
		st := c.status()
		if g := st.Groups[0]; g.Health != Unavailable || strings.Contains(g.Text, named) != tc.named || !tc.named && strings.Contains(g.Text, "durable") {
			t.Errorf("slowest round %d us: control plane %s, %q", tc.slowUs, StateName(g.Health), g.Text)
		}
		var s Seen
		df := c.diff(&s, at)
		df = c.diff(&s, at.Add(df.Wait()))
		r := rowOf(df, "no-leader")
		if r == nil || r.Class != Act || strings.Contains(r.Text, named) != tc.named || strings.Contains(r.Action, "disk") != tc.named {
			t.Errorf("slowest round %d us: no-leader row %+v", tc.slowUs, r)
		}
	}
}

// Within a failover the no-leader row settles, as status's "electing a leader" does, and names no
// disk: status names the slow voter only past Failover, and a takeover still in budget has no cause
// to point at.
func TestANoLeaderRowWithinAFailoverNamesNoDisk(t *testing.T) {
	c := leaderless(2_400_000)
	var s Seen
	r := rowOf(c.diff(&s, at), "no-leader")
	if r == nil || r.Class != Settling {
		t.Fatalf("no-leader row %+v, want settling", r)
	}
	if strings.Contains(r.Text, "durable") || strings.Contains(r.Action, "disk") {
		t.Errorf("a no-leader row still settling names a disk: text %q, action %q", r.Text, r.Action)
	}
}

// Of two voters past SlowRound, the slower is named.
func TestAFailoverPastItsBudgetNamesTheSlowerOfTwoSlowVoters(t *testing.T) {
	c := leaderless(300_000)
	c.node(12).Replicas[0].SlowestRoundUs = 2_400_000
	c.noLead = Failover + Failover
	g := c.status().Groups[0]
	if !strings.Contains(g.Text, "node-12's control-plane voter took 2.4s") {
		t.Errorf("control plane %q, want node-12 named", g.Text)
	}
}

// A leader whose round in flight has waited half its hang threshold or more says so in its group's
// status line, the threshold included, and past the threshold that it took its disk for hung, for
// the control-plane group and a metadata group alike; one under half says nothing.
func TestALeaderNearItsHangThresholdShowsInStatus(t *testing.T) {
	for _, tc := range []struct {
		roundUs core.Tick
		want    string
	}{
		{1_600_000, "its leader's round has waited 1.6s on its disk, of the 2s after which it takes that disk for hung"},
		{2_500_000, "its leader's round has waited 2.5s on its disk, past its 2s threshold: it has taken that disk for hung"},
		{990_000, ""},
	} {
		c := newCluster(3)
		for _, n := range []uint32{10, 1} {
			c.node(n).Replicas[0].RoundUs, c.node(n).Replicas[0].HungAfterUs = tc.roundUs, 2_000_000
		}
		for _, g := range c.status().Groups[:2] {
			if tc.want == "" && strings.Contains(g.Text, "on its disk") || !strings.Contains(g.Text, tc.want) {
				t.Errorf("round %d us of 2 s: group %d (control plane %v) reads %q", tc.roundUs, g.Group, g.Control, g.Text)
			}
		}
	}
}
