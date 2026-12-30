package ops

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// asking adds voter 11, which answers while it has no log.
func asking(c *cluster, v *CtlVoter) {
	c.node(10).Node.Hosts = append(c.node(10).Node.Hosts, Host{Node: 11, Addr: "10.0.0.11:7100", Ctl: true})
	c.facts = append(c.facts, &Facts{Schema: FactsV1, Node: Node{ID: 11}, CtlVoter: v})
}

// A voter whose format failed after its ask cleared it is named with its error, not as a node status
// cannot reach, and explain node, where the item points, says so too.
func TestStatusNamesAVoterWhoseFormatFailed(t *testing.T) {
	c := newCluster(1)
	asking(c, &CtlVoter{FormatError: "lsm: bad config"})
	st := c.status()
	if text, want := st.Text(), "node-11 could not format its control-plane disk file: lsm: bad config; it stays up with no log"; !strings.Contains(text, want) || st.Fires("node_unreached") {
		t.Fatalf("status says\n%s\nwant it to hold %q", text, want)
	}
	if out, err := st.Explain("node", "11"); err != nil || !strings.Contains(out, "\nvoter    node-11 could not format its control-plane disk file: lsm: bad config;") {
		t.Fatalf("explain node 11 (%v):\n%s", err, out)
	}
}

func TestStatusNamesAnAskingVoterAndWhatItWaitsOn(t *testing.T) {
	c := newCluster(1)
	asking(c, &CtlVoter{Asking: true, Silent: []uint32{2}, NoLog: []uint32{3}})
	if text, want := c.status().Text(), "node-11 has no control-plane log and asks every voter before it makes one; nodes [2] have not answered; nodes [3] answered with no log"; !strings.Contains(text, want) {
		t.Fatalf("status says\n%s\nwant it to hold %q", text, want)
	}
}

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

	rule(t, c, "voter_fenced", Degraded)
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
	rule(t, c, "voter_replaced", Healthy)
}

// rule fails unless status raises an item of rule id, at state.
func rule(t *testing.T, c *cluster, id string, state State) {
	t.Helper()
	for _, it := range c.status().Now {
		if it.Rule == id && it.State == state {
			return
		}
	}
	t.Fatalf("status raises no %s at %s: %+v", id, StateName(state), c.status().Now)
}

// TestExplainGroupNamesADownRemovedVoterFromTheLeadersReports: node-12, which a plan removed, is
// not read; the leader's last report of it says so, first while the plan completes, then once
// told to delete itself, then after a failover as one the new leader never heard. Read, its own
// answer says more and the leader's report is not repeated.
func TestExplainGroupNamesADownRemovedVoterFromTheLeadersReports(t *testing.T) {
	c := newCluster(3)
	c.node(10).Replicas[0].Voters = []uint64{1, 2}
	c.node(10).Ctl.Groups[0].Voters = c.node(10).Ctl.Groups[0].Voters[:2]
	l := c.node(10).Leader
	l.RemovedVoters = []RemovedVoter{{Node: 12, Replica: 3, HeardAgeUs: 2_500_000}}
	c.unread = append(c.unread, 12)
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease; node-12, removed, last heard 2.5s ago, waits for the plan that removed it to complete"})
	l.RemovedVoters[0].Told = true
	holds(t, "explain", explainCtl(t, c), []string{"voters   node-12, removed, last heard 2.5s ago, told to delete itself"}, "voter    node-12")
	l.RemovedVoters[0] = RemovedVoter{Node: 12, Replica: 3, NotHeard: true, Told: true}
	holds(t, "status", c.status().Text(), []string{"node-12, removed, not heard since this leader took office, told to delete itself"}, "last heard")

	c.unread = c.unread[:len(c.unread)-1]
	c.node(12).CtlVoter = &CtlVoter{Removed: true, DeletionRound: 1}
	holds(t, "explain", explainCtl(t, c), []string{"node-12, removed, asks round 1"}, "last heard")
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

	cv.DeletionError = "meta: the applied ctl/voters: meta: malformed"
	holds(t, "explain", explainCtl(t, c), []string{"node-12, removed, cannot tell which of its records no answer holds: meta: the applied ctl/voters"}, "it deletes itself")
	cv.DeletionError = ""

	cv.DeletionDurable = true
	holds(t, "explain", explainCtl(t, c), []string{"node-12, removed, holds its deletion durable: it tells the voters until an answer holds it deleted; the group has not committed it deleted"})

	c.node(10).Ctl.VotersDeleted = []uint32{12}
	holds(t, "status", c.status().Text(), []string{"control plane: leader under its lease\n"}, "node-12, removed")
	holds(t, "explain", explainCtl(t, c), []string{"voters   node-12 was deleted: the group committed it"}, "node-12, removed")
}

// explain node prints a voter line for each voter item, and none for a voter with nothing to say.
func TestExplainNodePrintsEachVoterItem(t *testing.T) {
	for _, v := range []CtlVoter{{FormatError: "lsm: bad config"}, {Fenced: true}, {Asking: true, Silent: []uint32{2}}, {}} {
		c := newCluster(1)
		asking(c, &v)
		out, err := c.status().Explain("node", "11")
		if line := strings.Contains(out, "\nvoter    node-11 "); err != nil || line != (v.FormatError != "" || v.Fenced || v.Asking) {
			t.Fatalf("explain node 11 for voter %+v (%v):\n%s", v, err, out)
		}
	}
}

// TestStatusNamesAVoterThatCannotReadTheRecord: a voter that runs its replica and answers with no
// control record is named with why, by the builds of the voters that read it, and what to do; on
// another build than theirs it keeps no upgrade walk from going on to it, and when it leads, or none
// reads it, the control plane reads as having no leader.
func TestStatusNamesAVoterThatCannotReadTheRecord(t *testing.T) {
	set := func(lead bool, builds ...string) *cluster {
		c := newCluster(3)
		for i, b := range builds {
			f := c.node(uint32(10 + i))
			f.Node.Build = strings.TrimSuffix(b, "!")
			if strings.HasSuffix(b, "!") {
				f.Ctl, f.Leader = nil, nil
			}
			f.Replicas[0].Lease = lead && i == 0
		}
		return c
	}
	walk := func(c *cluster) *Status {
		d := c.discover(admin(1), admin(2), admin(3), admin(10), admin(11), admin(12))
		return Assess(&Input{Cluster: "homelab", At: at, Reads: d.Reads(), Upgrading: true})
	}

	c := set(true, "new", "old!", "new")
	holds(t, "status", c.status().Text(), []string{"node-11, on release 7 (old), cannot read the control record; node-10, on release 7 (new), reads it, so another build wrote it: run that one on node-11; it still votes and stores", "run the build that reads the record"})
	rule(t, c, "voter_cannot_read", Degraded)
	if st := walk(c); st.State != Healthy || !st.Fires("voter_cannot_read") {
		t.Fatalf("mid-upgrade, status reads %s, its items %+v", st.Name, st.Now)
	}
	if text, err := c.status().Explain("node", "11"); err != nil || !strings.Contains(text, "\nvoter    node-11, on release 7 (old), cannot read the control record") {
		t.Fatalf("explain node 11 (%v):\n%s", err, text)
	}

	st := walk(c)
	safe(t, st, 10, false, "node-10 can read the control record and another voter cannot")
	safe(t, st, 12, false, "node-12 can read the control record and another voter cannot")
	safe(t, st, 11, true)
	st = walk(set(true, "new", "old!", "old!"))
	safe(t, st, 10, false)
	safe(t, st, 11, true)

	c = set(true, "new", "new!", "old")
	holds(t, "status", c.status().Text(), []string{"node-10, on the same build, reads it, so node-11's copy is damaged"})
	if st := walk(c); st.State != Degraded {
		t.Fatalf("mid-upgrade with a damaged copy, status reads %s", st.Name)
	}

	c = set(true, "old!", "new", "new")
	c.noLead = Failover + time.Second
	const lead = "node-10 holds the lead but cannot read the control record"
	holds(t, "status", c.status().Text(), []string{"no leader for 9s", lead, "restart that voter"})
	rule(t, c, "no_leader", Unavailable)
	var s Seen
	if r := rowOf(c.diff(&s, at), "no-leader"); r == nil || !strings.Contains(r.Text, lead) {
		t.Fatalf("no-leader row %+v", r)
	}

	c = set(true, "old!", "old!", "old!")
	holds(t, "status", c.status().Text(), []string{lead, "node-12, on release 7 (old), cannot read the control record, nor can any other voter that answered", "a metadata export does not hold this record"})
	c.noLead = Failover + time.Second
	st = c.status()
	for _, it := range st.Now {
		if (it.Rule == "no_leader" || it.Rule == "no_control_plane_read" || it.Rule == "voter_cannot_read") && it.Action != noReader {
			t.Errorf("with no voter that reads the record, %s says to %s", it.Rule, it.Action)
		}
		if strings.Contains(it.Text, "no control-plane voter answered") {
			t.Errorf("every voter answered, and %s says %s", it.Rule, it.Text)
		}
	}
	if !st.Fires("no_leader") || !st.Fires("no_control_plane_read") {
		t.Fatalf("items %+v", st.Now)
	}
}

// An unreached node with no disk left is not said to hold nothing while the control group lists it as a voter, though no node read has it
// in its -ctl list, a metadata group or a PG still names it, or a PG lacks chunks that only a disk retired from it may hold.
func TestAnUnreachedNodeStillNamedIsNotSaidToHoldNothing(t *testing.T) {
	for _, c := range []struct {
		why  string
		set  func(k *Ctl, m *Member)
		left bool
	}{
		{"nothing names it", func(*Ctl, *Member) {}, true},
		{"a disk the map has up", func(k *Ctl, _ *Member) { k.Disks[3].Up, k.Disks[3].Gone = true, false }, false},
		{"the session table", func(k *Ctl, _ *Member) {
			k.Sessions.Sessions = append(k.Sessions.Sessions, SessionEntry{ID: 9, Node: 20, Incarnation: 1})
		}, false},
		{"the control group", func(k *Ctl, _ *Member) { k.Groups[0].Voters = append(k.Groups[0].Voters, Voter{ID: 4, Node: 20}) }, false},
		{"a metadata group", func(k *Ctl, _ *Member) { k.Groups[1].Voters[2].Node = 20 }, false},
		{"a PG", func(k *Ctl, _ *Member) {
			k.Table.Pools[0].PGs[0].Members[1].Disk = 9
		}, false},
		{"unfound chunks", func(_ *Ctl, m *Member) {
			m.UnfoundKept = []Listed{{Pool: 1, PG: m.PG, Chunk: Chunk{Volume: 1, Inode: 2}, Kept: 1<<32 | 227}}
		}, false},
	} {
		cl := newCluster(1)
		k := cl.node(10).Ctl
		k.Disks = append(k.Disks, RecordedDisk{Disk: 9, Log: 109, Node: 20, Device: 9, Class: "ssd", Gone: true})
		cl.facts = append(cl.facts, &Facts{Schema: FactsV1, Node: Node{ID: 20}})
		cl.node(10).Node.Hosts = append(slices.Clone(cl.node(10).Node.Hosts), Host{Node: 20, Addr: "10.0.0.20:0"})
		cl.unread = append(cl.unread, 20)
		c.set(k, &cl.node(1).Members[0])
		st := cl.status()
		i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "node_unreached" })
		if i < 0 || strings.HasPrefix(st.Now[i].Action, "nothing if the node has left") != c.left {
			t.Errorf("%s: items %+v", c.why, st.Now)
		}
	}
}

// An unreached node that may just have stopped is not said to have left, and one in the voters' lists that a plan removed is.
func TestAnUnreachedNodeThatJustStoppedOrWasRemoved(t *testing.T) {
	c := newCluster(1)
	c.facts = append(c.facts, &Facts{Schema: FactsV1, Node: Node{ID: 20}})
	c.node(10).Node.Hosts = append(slices.Clone(c.node(10).Node.Hosts), Host{Node: 20, Addr: "10.0.0.20:0", Ctl: true})
	c.node(10).Leader.RemovedVoters = []RemovedVoter{{Node: 20}}
	c.unread = append(c.unread, 20)
	action := func() string {
		st := c.status()
		i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.Contains(it.Text, "can't reach node-20") })
		if i < 0 {
			t.Fatalf("node 20 is not named:\n%s", st.Text())
		}
		return st.Now[i].Action
	}
	if a := action(); !strings.HasPrefix(a, "nothing if the node has left") {
		t.Errorf("a removed voter: %q", a)
	}
	c.unanswered = []Unanswered{{Node: 20}}
	if a := action(); strings.Contains(a, "nothing if") {
		t.Errorf("a node that may have just stopped: %q", a)
	}
}
