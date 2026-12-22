package ops

import (
	"slices"
	"strings"
	"testing"
)

func TestExplainPGNamesWhatPeeringWaitsOn(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerWaits, m.PeerAsked = false, "peering", []uint32{3}, 8
	if s, err := c.status().Explain("pg", "1.0"); err != nil || !strings.Contains(s, "\npeering  waits on node-3 (disk 3) to answer (asked 8 times)\n") {
		t.Fatalf("explain pg: %v\n%s", err, s)
	}
	m.PeerWaits, m.PeerAsked, m.PeerPersist = []uint32{2, 3}, 1, true
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "\npeering  waits on node-2 (disk 2), node-3 (disk 3) to persist its missing list (asked 1 times)\n") {
		t.Fatalf("explain pg once decided:\n%s", s)
	}
	m.PeerWaits = nil
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "\npeering  every member asked has answered") {
		t.Fatalf("explain pg with no wait:\n%s", s)
	}
}

func TestExplainPGBelowMinLiveSaysPeeringHasNotStarted(t *testing.T) {
	c := newCluster(1)
	c.node(10).Leader.Pools[0].Blocked = []Blocked{{PG: 0, Stopped: true, Candidates: []uint32{2, 3}}}
	m := &c.node(1).Members[0]
	m.Active, m.State = false, "peering"
	for _, f := range c.facts {
		if f.Table.Pools != nil {
			for k := 1; k < 3; k++ {
				f.Table.Pools[0].PGs[0].Members[k].Mark = "down"
			}
		}
	}
	const want = "\npeering  not started: 1 of its members up, and the pool's min_live is 2\n"
	if s, err := c.status().Explain("pg", "1.0"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain pg lacks %q: %v\n%s", want, err, s)
	}
}

func TestPeeringNamesAMemberWhoseLogIsFull(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerWaits, m.PeerAsked, m.PeerPersist = false, "peering", []uint32{3}, 900, true
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Space = LogSpace{FreeSegments: 2, ReserveSegments: 9, LentSegments: 2, Naming: "strict", DurableLSN: 70, NamedLSN: 40, FloorLSN: 12, NewestReplayLSN: 30, Stalled: true, Persisting: 1}
	st := c.status()
	full := "disk 3 (node-3), whose log is full with 1 missing list to persist"
	if i := slices.IndexFunc(st.Now, func(it Item) bool { return it.Rule == "pg_peering" }); i < 0 || !strings.Contains(st.Now[i].Text, full) {
		t.Fatalf("status lacks %q: %+v", full, st.Now)
	}
	if s, _ := st.Explain("pg", "1.0"); !strings.Contains(s, "peering  waits on node-3 (disk 3, whose log is full with 1 missing list to persist) to persist") {
		t.Fatalf("explain pg:\n%s", s)
	}
	if d, _ := st.ExplainDoc("pg", "1.0"); !slices.Equal(d.PeeringWaited, []WaitedDisk{{Disk: 3, Node: 3, LogFull: true, Persisting: 1}}) {
		t.Fatalf("explain pg -o json's peering wait: %+v", d.PeeringWaited)
	}
	m.PeerPersist, k.Space.Persisting = false, 2
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "peering  waits on node-3 (disk 3, whose log is full with 2 missing lists to persist) to answer") {
		t.Fatalf("explain pg waiting on an answer:\n%s", s)
	}
	k.Space.Persisting = 1
	want := "log      2 segments free, reserve 9, 2 lent; durable LSN 70, a restart loads the manifest at LSN 40, replay floor 12, newest replay point 30; naming the newest manifest (strict); items wait for room, while it persists 1 missing list, which peering waits on\n"
	if s, _ := st.Explain("disk", "3"); !strings.Contains(s, want) {
		t.Fatalf("explain disk lacks %q:\n%s", want, s)
	}
	k.Space.Stalled = false
	if s, _ := c.status().Explain("pg", "1.0"); strings.Contains(s, "log is full") {
		t.Fatalf("explain pg names a full log on a disk with room:\n%s", s)
	}
}

// A PG given up waits for every disk left: status and explain pg name the silent one and what to do, also once the leader has called the PG stopped for waiting so long.
func TestAGivenUpPGNamesTheDiskItWaitsFor(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		c := newCluster(1)
		m := &c.node(1).Members[0]
		m.Active, m.State, m.PeerWaits, m.PeerAsked, m.PeerGivenUp = false, "peering", []uint32{3}, 40, true
		if stopped {
			c.node(10).Leader.Pools[0].Blocked = []Blocked{{PG: 0, Stopped: true}}
		}
		st := c.status()
		want := "node-3 (disk 3): it was given up, and each disk left may hold the only copy of a write: bring back each of these, or if one is lost for good run rock-solid disk lost with its number, then rock-solid pg give-up 1 0 again"
		if !slices.ContainsFunc(st.Now, func(it Item) bool { return strings.Contains(it.Text, "PG 1.0 waits on "+want) }) {
			t.Errorf("stopped %v: status lacks %q: %+v", stopped, want, st.Now)
		}
		if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, "\npeering  waits on node-3 (disk 3) to answer (asked 40 times); it was given up") {
			t.Errorf("stopped %v: explain pg: %v\n%s", stopped, err, s)
		}
		if d, _ := st.ExplainDoc("pg", "1.0"); len(d.PeeringWaited) != 1 || d.PeeringWaited[0].Disk != 3 {
			t.Errorf("stopped %v: explain pg -o json's peering wait: %+v", stopped, d.PeeringWaited)
		}
	}
}
