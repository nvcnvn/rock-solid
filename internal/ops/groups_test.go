package ops

import (
	"slices"
	"strings"
	"testing"
)

// lostVoter is #92 on newCluster: group 2's voter on node 3 is a replacement no leader reached, at
// term 0 with nothing committed, and node 2's drive, holding its voter, was zeroed and started as
// node 4, so the record keeps disk 2 down while disk 4 reports from its drive and no node names
// node 2 among its peers. Every disk's device is one path's, as with plain /dev/vdb on each host.
func lostVoter(c *cluster) {
	stopped(c)
	k := c.node(10).Ctl
	k.Disks = append(k.Disks, RecordedDisk{Disk: 4, Log: 204, Node: 4, Device: 7, Up: true, Class: "ssd"})
	for _, f := range c.facts {
		f.Node.Hosts = slices.DeleteFunc(slices.Clone(f.Node.Hosts), func(h Host) bool { return h.Node == 2 })
	}
}

// stopped is lostVoter with node 2 merely stopped: its disk down, its node still every node's peer.
func stopped(c *cluster) {
	k := c.node(10).Ctl
	for i := range k.Disks {
		k.Disks[i].Device = 7
	}
	c.down(2, 120_000_000)
	for _, n := range []uint32{1, 3} {
		c.node(n).Replicas[0].Leader = 0
	}
	c.node(3).Replicas[0].Term, c.node(3).Replicas[0].Commit = 0, 0
}

// A group whose voters with a log are no majority once a voter's drive reports as another disk
// names a restore; with that voter's node merely stopped it keeps group_no_majority, whose action
// is "bring a voter's node back".
func TestAGroupsMajorityLostForGoodNamesARestore(t *testing.T) {
	c := newCluster(1)
	lostVoter(c)
	st := c.status()
	if !st.Fires("group_lost") || st.Fires("group_no_majority") || st.Rule != "group_lost" ||
		!strings.Contains(st.Text(), "replica 2's disk 2 was on node-2, which no node names among its peers, and its drive reports as disk 4 on node-4, so no majority of its voters with a log can return, and only a restore from a metadata export brings the group back") {
		t.Fatalf("a voter's drive zeroed under a new node:\n%s", st.Text())
	}
	c = newCluster(1)
	stopped(c)
	if st = c.status(); st.Fires("group_lost") || st.Rule != "group_no_majority" || strings.Contains(st.Text(), "restore") {
		t.Fatalf("a voter's node stopped:\n%s", st.Text())
	}
}

// Every storage node stopped, each host's drive on one path (/dev/vdb), is no lost group: the
// control-plane voters name only the peers connected to them, so no node read names the stopped
// nodes, and a later disk on another node reports from the same device ID.
func TestStoppedNodesOnOnePathAreNoLostGroup(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	for i := range k.Disks {
		k.Disks[i].Device = 7
	}
	for _, n := range []uint32{1, 2, 3} {
		c.down(n, 120_000_000)
	}
	f := c.node(10)
	f.Node.Hosts = slices.DeleteFunc(slices.Clone(f.Node.Hosts), func(h Host) bool { return !h.Ctl })
	if st := c.status(); st.Fires("group_lost") || strings.Contains(st.Text(), "restore") {
		t.Fatalf("every storage node stopped:\n%s", st.Text())
	}
}

// A group no node can hold yet says that no drive is in the cluster, not that no node joined, and names those under format.
func TestAGroupWithNoVoterNamesTheDrivesUnderFormat(t *testing.T) {
	c := newCluster(1)
	c.node(10).Ctl.Groups[1].Voters = nil
	const none = "metadata group 2: no voter placed yet: no node that holds metadata has a drive in the cluster"
	text := func() string {
		for _, it := range c.status().Now {
			if strings.HasPrefix(it.Text, "metadata group 2") {
				return it.Text
			}
		}
		return ""
	}
	if got := text(); got != none {
		t.Errorf("no drive under format: %q", got)
	}
	c.node(1).Disks = []Disk{startingDrive("formatting", 1, 0), startingDrive("formatting", 1, 0)}
	c.node(3).Disks = append(c.node(3).Disks, startingDrive("formatting", 1, 0))
	if got, want := text(), none+", with 2 drives of node-1, 1 drive of node-3 still under format"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

// A new voter whose disk's store keeps failing the round naming it for room has not started: status
// says so in its group's item and explain gives the failures, rather than an empty replica no
// leader reached.
func TestAVoterWaitingForRoomToBeNamedSaysSo(t *testing.T) {
	c := newCluster(1)
	r := &c.node(3).Replicas[0]
	r.Term, r.Commit, r.Leader, r.NamingRetries = 0, 0, 0, 4
	st := c.status()
	i := slices.IndexFunc(st.Now, func(it Item) bool { return strings.HasPrefix(it.Text, "metadata group 2") })
	if i < 0 || !strings.Contains(st.Now[i].Text, "1 not started, its disk short of room for the round that names it") {
		t.Fatalf("items %+v", st.Now)
	}
	out, err := st.Explain("group", "2")
	if err != nil || !strings.Contains(out, "replica 3 on disk 3, not started: the round naming it on its disk failed for room 4 times") {
		t.Fatalf("explain group 2: %v\n%s", err, out)
	}
}

// Explain group says that a leader is handing its leadership on, and to which replica.
func TestExplainGroupSaysALeaderHandsOn(t *testing.T) {
	c := newCluster(1)
	c.node(1).Replicas[0].HandingTo = 3
	const want = ", handing its leadership to replica 3 and taking no change until that ends"
	if s, err := c.status().Explain("group", "2"); err != nil || strings.Count(s, want) != 1 {
		t.Fatalf("explain group lacks %q: %v\n%s", want, err, s)
	}
	c.node(10).Replicas[0].HandingTo = 3
	if s, err := c.status().Explain("group", "control-plane"); err != nil || strings.Count(s, want) != 1 {
		t.Fatalf("explain group control-plane lacks %q: %v\n%s", want, err, s)
	}
}
