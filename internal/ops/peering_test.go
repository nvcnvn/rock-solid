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
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "\npeering  every member persisted its missing list; the primary serves once the leader's table records the interval active\n") {
		t.Fatalf("explain pg waiting for the table:\n%s", s)
	}
	c.unread = []uint32{10}
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "records the interval active, and this read found no control-plane leader to record it: no voter answered\n") {
		t.Fatalf("explain pg waiting for the table with no leader:\n%s", s)
	}
	c.unread = nil
	m.PeerPersist = false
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

// A PG whose members all passed a lost record has no disk left that can say what it keeps: status and explain pg name them and
// the give-up that ends the wait. While another disk is silent, they name that one first.
func TestAPGOfLostMembersNamesTheGiveUp(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerAsked, m.PeerLost = false, "peering", 40, []uint32{1, 2, 3}
	st := c.status()
	want := "node-1 (disk 1), node-2 (disk 2), node-3 (disk 3) passed a log record that could not be read, or lacks a decision the table shows it made, so none of them can say what the PG keeps, and no other disk is left that can: rock-solid pg give-up 1 0 goes on with what they hold, taken at their word"
	if !slices.ContainsFunc(st.Now, func(it Item) bool { return strings.Contains(it.Text, "PG 1.0: "+want) }) {
		t.Errorf("status lacks %q: %+v", want, st.Now)
	}
	if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, "\npeering  "+want+"\n") {
		t.Errorf("explain pg: %v\n%s", err, s)
	}
	m.PeerLost, m.PeerWaits = []uint32{1, 2}, []uint32{3}
	if s, err := c.status().Explain("pg", "1.0"); err != nil || !strings.Contains(s, "waits on node-3 (disk 3) to answer (asked 40 times); node-1 (disk 1), node-2 (disk 2) passed a log record that could not be read, or lacks a decision the table shows it made, so none of them can say what the PG keeps: bring back the disks it waits on") {
		t.Errorf("explain pg with disk 3 silent: %v\n%s", err, s)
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

// The leader refuses a give-up while a member that is down may return, so status and explain pg say to bring it back, or to
// declare it lost, before the give-up. Once it is declared lost they name the give-up alone.
func TestALostMembersGiveUpWaitsForADownMember(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerAsked, m.PeerLost, m.Interval = false, "peering", 40, []uint32{1}, 3
	ctl := c.node(10).Ctl
	pg := &ctl.Table.Pools[0].PGs[0]
	pg.Interval, pg.Members[1].Mark, pg.Members[2].Mark = 3, "down", "maintenance"
	says := func(want string) {
		t.Helper()
		st := c.status()
		if !slices.ContainsFunc(st.Now, func(it Item) bool { return strings.Contains(it.Text, want) }) {
			t.Errorf("status lacks %q: %+v", want, st.Now)
		}
		if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, want) {
			t.Errorf("explain pg lacks %q: %v\n%s", want, err, s)
		}
	}
	says("none of them can say what the PG keeps: first bring back node-2 (disk 2), node-3 (disk 3), or if one is off for good run rock-solid disk lost with its number; if the PG still waits then, rock-solid pg give-up 1 0 goes on")
	ctl.Disks[2].Gone = true
	says("first bring back node-2 (disk 2), or if")
	ctl.Disks[1].Gone = true
	says("and no other disk is left that can: rock-solid pg give-up 1 0")
}

// status says of a disk past a lost record that a PG of it waits for another member only while one is left that can answer:
// for a PG whose every disk left passed one, it names the PG as stuck, as the PG's own line beside it does.
func TestADiskPastALostRecordNamesThePGsNoOtherDiskCanSpeakFor(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerAsked, m.PeerLost = false, "peering", 40, []uint32{1, 2, 3}
	pgs := []PGName{{Pool: 1, PG: 0}, {Pool: 1, PG: 7}}
	st := c.status()
	if got, want := st.lostPGsText(pgs), "waiting for another member to say what they keep: 1 PG; no disk left can say what these PGs keep: 1.0"; got != want {
		t.Errorf("one stuck PG of two: %q; want %q", got, want)
	}
	m.PeerWaits = []uint32{3}
	st = c.status()
	if got, want := st.lostPGsText(pgs), "waiting for another member to say what they keep: 2 PGs"; got != want {
		t.Errorf("with disk 3 yet to answer: %q; want %q", got, want)
	}
}

// A PG held after a metadata restore: status and explain pg name the disk that can say whether a purge was carried out, before any
// disk past a lost record, and the steps that end the wait without it.
func TestAPGHeldAfterARestoreNamesTheDiskThatCanSay(t *testing.T) {
	c := newCluster(1)
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerAsked, m.PeerWaits, m.PeerHeld, m.PeerLost = false, "peering", 40, []uint32{3}, []uint32{3}, []uint32{2}
	st := c.status()
	want := "only node-3 (disk 3) can say whether it was carried out: bring it back, and the data stays if it was not. If the disk is lost for good run rock-solid disk lost with its number, then rock-solid pg give-up 1 0"
	if !slices.ContainsFunc(st.Now, func(it Item) bool {
		return strings.Contains(it.Text, "PG 1.0: a storage machine was paused") && strings.Contains(it.Text, want)
	}) {
		t.Errorf("status lacks %q: %+v", want, st.Now)
	}
	if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, "\npeering  waits on node-3 (disk 3) to answer (asked 40 times); a storage machine was paused") || !strings.Contains(s, want) {
		t.Errorf("explain pg: %v\n%s", err, s)
	}
}
