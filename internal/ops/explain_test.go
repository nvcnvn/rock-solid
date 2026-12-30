package ops

import (
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// Explain pg says of each member whether recovery can read from it and why: an up member of the
// interval holding a chunk's kept version clean is a source, and so is one down only because its log
// is full, for what it held clean at peering, unless the primary's decision did not count its reply
// or a recovery read found it without a kept version; a down disk of any other cause and one in
// maintenance are not, and one lacking copies is only for what it holds.
func TestExplainPGSaysWhyEachMemberIsOrIsNotARecoverySource(t *testing.T) {
	c := newCluster(1)
	c.down(3, 30_000_000)
	c.node(10).Leader.Disks[2].Cause = "failed"
	c.short(0, 1)
	s, err := c.status().Explain("pg", "1.0")
	for _, want := range []string{
		"copy                   mark         data          recovery source\n",
		"disk 1 (node-1)        up, primary  clean         yes: up, holds every kept version clean\n",
		"disk 2 (node-2)        up, copy     lacks copies  for what it holds: not of the copies it lacks, which recovery writes to it\n",
		"disk 3 (node-3)        down, copy   -             no: down, failed; recovery reads only up members and those down for a full log; it rejoins after slow_disk_window (1m0s) of normal heartbeats, which have not started; sooner while a PG it belongs to cannot serve without it\n",
	} {
		if err != nil || !strings.Contains(s, want) {
			t.Fatalf("explain pg lacks %q: %v\n%s", want, err, s)
		}
	}
	c.node(1).Disks[0].Error = "the log failed"
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "yes: up, holds every kept version clean; its disk is failing (its store stopped: the log failed), so a read there may fail and move to another source\n") {
		t.Fatalf("explain pg of an up member whose store stopped:\n%s", s)
	}
	c.node(10).Leader.Disks[2].Cause = "full"
	prim := &c.node(1).Members[slices.IndexFunc(c.node(1).Members, func(m Member) bool { return m.Pool == 1 && m.PG == 0 && m.Role == "primary" })]
	for _, f := range []struct {
		replied, gone uint8
		want          string
	}{
		{1 << 2, 0, "for what it held clean at peering: down only because its log is full, which recovery still reads\n"},
		{0, 0, "not yet: down only because its log is full and not reached at peering, so a chunk only it holds clean is unfound until a recovery read of it there serves the kept version\n"},
		{1 << 2, 1 << 2, "no: down only because its log is full, and it refused a recovery read at the current table, its disk formatted again, so recovery reads it no more this interval\n"},
	} {
		prim.DownReplied, prim.FullGone = f.replied, f.gone
		if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, f.want) {
			t.Fatalf("explain pg of a member down for a full log, replied %b, gone %b:\n%s", f.replied, f.gone, s)
		}
	}
	prim.DownReplied, prim.FullGone, prim.RecoveryReads = 1<<2, 0, []SourceReads{{Disk: 3, Reads: 2, OldestAgeUs: 12_000_000}}
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "which recovery still reads; 2 recovery reads out to it, the oldest 12s old\n") {
		t.Fatalf("explain pg of a member the primary has recovery reads out to:\n%s", s)
	}
	prim.RecoveryReads = nil
	c.node(10).Ctl.Table.Pools[0].PGs[0].Members[2].Mark = "maintenance"
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, "no: in maintenance, it counts toward min_live but recovery does not read it\n") {
		t.Fatalf("explain pg of a member in maintenance:\n%s", s)
	}
}

// Status says a pool's cannot_reprotect is held false while PGs copy, as it says one held true in its
// item: a figure that would raise it may be hidden until the copies end (#103).
func TestStatusSaysCannotReprotectHeldFalseWhileCopying(t *testing.T) {
	c := newCluster(1)
	p := &c.node(10).Leader.Pools[0]
	p.Held, p.Reprotectable, p.ReprotectCopying = 1050, 1000, 2
	const want = "\npool 1    cannot_reprotect held false while 2 PGs copy, last evaluated while no PG copied\n"
	if s := c.status().Text(); !strings.Contains(s, want) {
		t.Fatalf("status lacks %q:\n%s", want, s)
	}
	p.ReprotectCopying = 0
	if s := c.status().Text(); strings.Contains(s, "held false") {
		t.Fatalf("status says held with no PG copying:\n%s", s)
	}
}

// Explain node says flap damping holds its disk down, as status's member_down item does: the node's
// own page otherwise showed only "disk 3    down".
func TestExplainNodeSaysFlapDampingHoldsItsDisk(t *testing.T) {
	c := newCluster(1)
	c.down(3, 30_000_000)
	l := &c.node(10).Leader.Disks[2]
	l.Cause, l.Damped, l.Flaps = "failed", true, 5
	const want = "disk 3    down, flap damping holds it down after 5 marks within flap_window\n"
	if s, err := c.status().Explain("node", "node-3"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain node lacks %q: %v\n%s", want, err, s)
	}
}

// Explain disk says the leader has not heard a disk since it took over, rather than an age that
// reads as a heartbeat at its takeover.
func TestExplainDiskSaysTheLeaderHasNotHeardIt(t *testing.T) {
	c := newCluster(1)
	l := &c.node(10).Leader.Disks[2]
	l.HeardAgeUs, l.NotHeard = 4_000_000, true
	const want = "\nheard    not since this leader took over, 0 marks within flap_window\n"
	if s, err := c.status().Explain("disk", "3"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain disk lacks %q: %v\n%s", want, err, s)
	}
}

// An eviction names the node that asked for it and when, so an operator can tell a lock owner's
// recall from a stray ask: in the sweeps only the leader's log said who.
func TestAnEvictionSaysWhoAskedAndWhen(t *testing.T) {
	c := newCluster(1)
	c.node(10).Leader.Evictions = []Eviction{{Session: 1, Node: 1, FenceInUs: 9_000_000, AskedBy: 2, AgeUs: 3_000_000}}
	st := c.status()
	const want = "; node-2 asked at 2026-11-28 14:06:27 UTC"
	i := slices.IndexFunc(st.Coming, func(it Item) bool { return it.Rule == "session_evicting" })
	if i < 0 || !strings.HasSuffix(st.Coming[i].Text, want) {
		t.Fatalf("coming up lacks %q: %+v", want, st.Coming)
	}
}

// Explain group names the voters of the configuration each replica applied, so a replica that never
// applied the plan's configuration, and so never campaigns for it, shows in one view (#92).
// Explain pg gives each copy's lag as its primary counts it, in text and document: a member that
// missed writes lacks their chunk copies, and none once recovery filled it.
func TestExplainPGGivesEachCopysLag(t *testing.T) {
	c := newCluster(1)
	c.short(0, 1)
	lag := func(lacks []uint32) []uint32 {
		for _, f := range c.facts {
			for i := range f.Members {
				if m := &f.Members[i]; m.PG == 0 && m.Role == "primary" {
					m.Lacks = lacks
				}
			}
		}
		d, err := c.status().ExplainDoc("pg", "1.0")
		if err != nil {
			t.Fatal(err)
		}
		var got []uint32
		for _, pm := range d.PG.Members {
			got = append(got, pm.Lacking)
		}
		return got
	}
	if got := lag([]uint32{0, 10, 0}); !slices.Equal(got, []uint32{0, 10, 0}) {
		t.Fatalf("explain pg -o json gives each copy lacking %v", got)
	}
	const want = "disk 2 (node-2)        up, copy     lacks copies  for what it holds: not of the 10 chunk copies it lacks, which recovery writes to it\n"
	if s, _ := c.status().Explain("pg", "1.0"); !strings.Contains(s, want) {
		t.Fatalf("explain pg lacks %q:\n%s", want, s)
	}
	for _, f := range c.facts {
		for i := range f.Members {
			if m := &f.Members[i]; m.PG == 0 && m.Role == "primary" {
				m.Short, m.Lacking = 0, 0
			}
		}
	}
	if got := lag(nil); !slices.Equal(got, []uint32{0, 0, 0}) {
		t.Fatalf("once recovery filled it, explain pg -o json gives each copy lacking %v", got)
	}
}

// Explain group gives the group's last leader changes, newest first, from its replicas' facts: a
// failover is one change, the new leader at its term, dated by the replica that learned it first,
// however many replicas report it.
func TestExplainGroupLeaderChanges(t *testing.T) {
	c := newCluster(1)
	for n, ch := range map[uint32][]LeaderChange{
		1: {{Term: 2, Leader: 1, AgeUs: 5_000_000}, {Term: 1, Leader: 2, AgeUs: 60_000_000}},
		2: {{Term: 2, Leader: 1, AgeUs: 7_000_000}, {Term: 1, Leader: 2, AgeUs: 59_000_000}},
		3: {{Term: 2, Leader: 1, AgeUs: 4_000_000}},
	} {
		c.node(n).Replicas[0].LeaderChanges = ch
	}
	st := c.status()
	d, err := st.ExplainDoc("group", "2")
	if want := []LeaderChange{{Term: 2, Leader: 1, AgeUs: 7_000_000}, {Term: 1, Leader: 2, AgeUs: 60_000_000}}; err != nil || !slices.Equal(d.Group.LeaderChanges, want) {
		t.Fatalf("explain group -o json gives leader changes %+v, not %+v: %v", d.Group.LeaderChanges, want, err)
	}
	s, _ := st.Explain("group", "2")
	for _, want := range []string{
		"leader   term 2: replica 1 on node-1, at " + Stamp(at.Add(-7*time.Second)) + "\n",
		"leader   term 1: replica 2 on node-2, at " + Stamp(at.Add(-time.Minute)) + "\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("explain group lacks %q:\n%s", want, s)
		}
	}
}

func TestExplainGroupNamesEachReplicasAppliedConfiguration(t *testing.T) {
	c := newCluster(1)
	c.node(2).Replicas[0].Voters = []uint64{1, 2}
	const want = "voter    node-2 replica 2 on disk 2, term 2, commit 10, follows replica 1, applied configuration's voters [1 2], up to date\n"
	if s, err := c.status().Explain("group", "2"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain group lacks %q: %v\n%s", want, err, s)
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
}

// Explain group says which replicas are up to date with the leader's commit and which catch up,
// and whether the group keeps a majority if one more voter stops, in its text and its document.
func TestExplainGroupSaysWhichReplicasCatchUp(t *testing.T) {
	c := newCluster(1)
	c.node(1).Replicas[0].Followers[0].Match = 7
	st := c.status()
	s, _ := st.Explain("group", "2")
	for _, want := range []string{"spare    keeps a majority of its voters up if one more node holding one of them stops\n", "replica 1 on disk 1, leader,",
		"node-2 replica 2 on disk 2, term 2, commit 10, follows replica 1, catching up: 3 entries behind the leader's commit\n",
		"node-3 replica 3 on disk 3, term 2, commit 10, follows replica 1, up to date\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("explain group lacks %q:\n%s", want, s)
		}
	}
	d, _ := st.ExplainDoc("group", "2")
	var got []string
	for _, r := range d.Group.Replicas {
		got = append(got, fmt.Sprintf("%d %s %d", r.ID, r.Progress, r.Behind))
	}
	if !d.Group.Spare || !slices.Equal(got, []string{"1 leader 0", "2 catching up 3", "3 up to date 0"}) {
		t.Errorf("explain group -o json: spare %v, replicas %q", d.Group.Spare, got)
	}
	c.down(3, 1)
	if d, _ := c.status().ExplainDoc("group", "2"); d.Group.Spare {
		t.Errorf("a group of three voters with one down keeps a majority if one more stops")
	}
}

// A follower its leader does not hear is cut off, not catching up, however far behind it is.
func TestExplainGroupSaysAFollowerNotHeardIsCutOff(t *testing.T) {
	c := newCluster(1)
	c.node(1).Replicas[0].Followers[0].Match, c.node(1).Replicas[0].Followers[0].Live = 7, false
	st := c.status()
	d, _ := st.ExplainDoc("group", "2")
	if r := d.Group.Replicas[1]; r.Progress != "cut off" || r.Behind != 3 {
		t.Errorf("a follower not heard: %+v", r)
	}
	if s, _ := st.Explain("group", "2"); !strings.Contains(s, "replica 2 on disk 2, term 2, commit 10, follows replica 1, cut off: the leader does not hear it, 3 entries behind its commit\n") {
		t.Errorf("explain group:\n%s", s)
	}
}

// Status says how many groups are short a voter and which lose their majority if one more node
// stops: a group with two voters on one node does, though one more voter stopping leaves it two.
func TestStatusNamesGroupsLosingMajorityWithOneMoreNode(t *testing.T) {
	c := newCluster(3)
	if st := c.status(); st.GroupsShort != 0 || len(st.GroupsNoSpare) != 0 {
		t.Fatalf("healthy: %d short, no spare %q", st.GroupsShort, st.GroupsNoSpare)
	}
	c.node(10).Ctl.Groups[1].Voters[2].Node = 1
	if st := c.status(); !slices.Equal(st.GroupsNoSpare, []string{"metadata group 2"}) {
		t.Errorf("two voters on node-1: no spare %q", st.GroupsNoSpare)
	}
	c = newCluster(3)
	c.down(3, 1)
	if st := c.status(); st.GroupsShort != 1 || !slices.Equal(st.GroupsNoSpare, []string{"metadata group 2"}) {
		t.Errorf("disk 3 down: %d short, no spare %q", st.GroupsShort, st.GroupsNoSpare)
	}
}

// Explain disk says what filled a log its store stopped on, and its cause says the log is full: in
// #108 a store stopped for no free segment read as a stalled disk, and only the code showed that
// its cleaner had nothing to take while one replica held the replay floor at 0.
func TestExplainDiskSaysWhatFilledAStoppedLog(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	c.node(10).Leader.Disks[2].Cause = "failed"
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Error, k.Blocks, k.Room, k.Fill = "no free segment", 65536, 19455, 8423
	k.LogFill = LogFill{UsedBlocks: 62384, LimitBlocks: 9830, NoVictim: "past the replay floor", NoVictimSegments: 3895, FloorIndex: "replica 2 of group 8",
		Refused: chunkstore.RefusedRoom, RefusedAgeUs: 1, FailedCheckpoints: 3, CheckpointFailedAgeUs: 1}
	s, _ := c.status().Explain("disk", "3")
	for _, want := range []string{
		"cause    its log is full: its store stopped with no free segment left and nothing its cleaner could free (see cleaner)\n",
		"fill     8423 live blocks; its used segments hold 62384 of its 65536; write_limit refuses writes once its live blocks and its share of the pool's grants reach 9830, not its used segments; room 19455 outside the reserve\n",
		"cleaner  no victim: 3895 segments past the replay floor; the newest checkpoint's lowest replay point is replica 2 of group 8's, LSN 0\n",
		"admit    last failed writes for want of a free segment at ",
		"checkpt  3 failed since the disk opened, the last at ",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
	k.LogFill.NoVictim, k.LogFill.Victim, k.LogFill.Refused = "", 812, chunkstore.RefusedLimit
	s, _ = c.status().Explain("disk", "3")
	for _, want := range []string{"cleaner  last victim segment 812, picked at ", "admit    last refused a write past write_limit at "} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
}

// Explain node says how many sends each link lost for want of a connection, summed over the node's
// loops with the newest's age and why: in eio35 a storage node's sends to a node it had no address
// for vanished, and its facts held no link at all.
func TestExplainNodeCountsSendsLostWithNoConnection(t *testing.T) {
	c := newCluster(1)
	f := c.node(2)
	f.Add(&Facts{Links: []Link{{Node: 6, SendsLost: 40, SendLostAgeUs: 9_000_000, SendLost: "ECONNREFUSED"}}})
	f.Add(&Facts{Links: []Link{{Node: 6, SendsLost: 2, SendLostAgeUs: 1_000_000, SendLost: "no address for 6:1"}}})
	if s, err := c.status().Explain("node", "node-2"); err != nil || !strings.Contains(s, "\nlink     to node-6: 42 sends lost with no connection, the last 1s ago: no address for 6:1\n") {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// Explain node names the frames each loop dropped because they did not decode, by kind.
func TestExplainNodeCountsFramesThatDidNotDecode(t *testing.T) {
	c := newCluster(1)
	f := c.node(2)
	for loop := range uint32(2) {
		f.Add(&Facts{Dropped: []DroppedFrames{{Loop: loop, Kind: "heartbeat", Frames: 40}}})
	}
	want := "\ndropped  loop 0: 40 frames of kind heartbeat that did not decode\ndropped  loop 1: 40 frames of kind heartbeat that did not decode\n"
	if s, err := c.status().Explain("node", "node-2"); err != nil || !strings.Contains(s, want) {
		t.Fatalf("explain node: %v\n%s", err, s)
	}
}

// Every status item shows its rule's action beside its explain command, not only the first
// item's command on the "next" line.
func TestStatusItemsShowTheirRulesAction(t *testing.T) {
	s := degraded().status()
	text := s.Text()
	for _, it := range append(s.Now, s.Coming...) {
		want := "      → " + RuleByID(it.Rule).Action + " · " + it.Explain + "\n"
		if it.Action != RuleByID(it.Rule).Action || !strings.Contains(text, "· "+it.Rule+"\n"+want) {
			t.Errorf("item %s lacks its rule's action %q:\n%s", it.Rule, want, text)
		}
	}
}

// Explain disk of a full disk gives the store's side, whether it is full and the decision room
// (free segments against the reserve, the segment lent to decisions), and its rejoin line never
// says "sooner": no PG's need brings back a disk with no room for a decision.
func TestExplainDiskNamesALostRecordAndThePGsStillLost(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Floor.Lost, k.Floor.LostPGs = 812, []PGName{{Pool: 1, PG: 0}, {Pool: 1, PG: 2}}
	s, _ := c.status().Explain("disk", "3")
	if want := "lost     replay passed a durable record at LSN 812 it could not read; PGs 1.0, 1.2 answer peering as lost until"; !strings.Contains(s, want) {
		t.Errorf("explain disk lacks %q:\n%s", want, s)
	}
	k.Floor.LostPGs = nil
	if s, _ = c.status().Explain("disk", "3"); !strings.Contains(s, "at LSN 812 it could not read; every PG of the disk has decided since") {
		t.Errorf("explain disk does not say every PG decided:\n%s", s)
	}
	k.Floor.Lost, k.Floor.LostPGs = 0, []PGName{{Pool: 1, PG: 2}}
	if s, _ = c.status().Explain("disk", "3"); !strings.Contains(s, "lost     an earlier replay passed a durable record it could not read; PG 1.2 answers peering as lost until it persists") {
		t.Errorf("explain disk does not name a PG still lost from an earlier replay:\n%s", s)
	}
}

// Explain disk of a store whose admission holds writes back gives its bucket and its open window,
// and says nothing of admission while the bucket charges nothing.
func TestExplainDiskGivesTheAdmissionBucket(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Admission = Admission{Charging: true, Measured: true, SharePercent: 75, RatePerSec: 4000, Tokens: -12, Carry: -30, Held: 2, WindowFreed: 0, WindowSpent: 96, WindowAgeUs: 400_000}
	s, _ := c.status().Explain("disk", "3")
	if want := "admit    holds back the next write of 2 chunks: -12 tokens left at 75% of the 4000 blocks/s the cleaner nets, carrying -30; its open window, 400ms old, freed 0 blocks and spent 96\n"; !strings.Contains(s, want) {
		t.Errorf("explain disk lacks %q:\n%s", want, s)
	}
	k.Admission.Charging, k.Admission.Held = false, 0
	if s, _ = c.status().Explain("disk", "3"); strings.Contains(s, "admit ") {
		t.Errorf("explain disk names admission that charges nothing:\n%s", s)
	}
}

func TestExplainDiskSaysAFullStoreHasNoRoomForACopy(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Space = LogSpace{FreeSegments: 9, ReserveSegments: 8, Full: true, DecisionRoom: true}
	c.node(10).Leader.Disks[2].Cause = "full"
	if s, _ := c.status().Explain("disk", "3"); !strings.Contains(s, "store    full: a recovery copy has no room: 9 segments free") {
		t.Errorf("explain disk of a disk that refuses recovery copies:\n%s", s)
	}
}

func TestExplainDiskGivesAFullStoresSide(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Space = LogSpace{FreeSegments: 8, ReserveSegments: 8, LentSegments: 1, Full: true}
	for _, x := range []struct{ cause, err, rejoin string }{
		{"full", "", "rejoin   once its heartbeats stop saying full"},
		{"failed", "no free segment", "rejoin   once a restart of its node opens its store with room"},
	} {
		c.node(10).Leader.Disks[2].Cause, c.node(10).Leader.Disks[2].Needed, k.Error = x.cause, true, x.err
		s, _ := c.status().Explain("disk", "3")
		for _, want := range []string{x.rejoin, "store    full: a PG's decision has no room: 8 segments free against a reserve of 8, the reserve segment lent to decisions in use\n"} {
			if !strings.Contains(s, want) || strings.Contains(s, "sooner") {
				t.Errorf("explain disk of a %s disk lacks %q or says sooner:\n%s", x.cause, want, s)
			}
		}
		if d, _ := c.status().ExplainDoc("disk", "3"); d.Cause == "" || !strings.HasPrefix("rejoin   "+d.Rejoin, x.rejoin) {
			t.Errorf("explain disk's document of a %s disk: cause %q, rejoin %q", x.cause, d.Cause, d.Rejoin)
		}
	}
}

// Explain disk says a disk is kept up though slow and how many items wait on its log's lanes: in
// bug38fix2 a write waiting behind a slow member's queue showed nowhere.
func TestExplainDiskSaysItIsKeptUpSlowAndItsQueue(t *testing.T) {
	c := degraded()
	c.unread = slices.DeleteFunc(c.unread, func(n uint32) bool { return n == 3 })
	ld := &c.node(10).Leader.Disks[2]
	ld.Mark, ld.Cause, ld.SlowKept = "up", "", true
	k := &c.node(3).Disks[slices.IndexFunc(c.node(3).Disks, func(d Disk) bool { return d.Disk == 3 })]
	k.Space = LogSpace{FreeSegments: 90, ReserveSegments: 8, Queued: 41}
	s, _ := c.status().Explain("disk", "3")
	for _, want := range []string{"\nslow     kept up though slower than slow_disk_factor", "; 41 items queued on its lanes\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
}

// Explain disk's floor line says when the gated write's PG no longer names the disk, which drops
// the write at its next activated interval, when its record failed to read, so it is logged again
// only on a backoff (heldrot), and when the store has stopped, which drops nothing (recrate B4).
func TestExplainDiskSaysWhatDropsTheWriteHoldingTheFloor(t *testing.T) {
	c := newCluster(1)
	k := &c.node(1).Disks[0]
	k.Floor = ReplayFloor{Held: true, Gated: true, Pool: 1, PG: 9, AgeUs: 1, LagBytes: 96 << 20, WindowBytes: 64 << 20}
	s, _ := c.status().Explain("disk", "1")
	if strings.Contains(s, "no longer names") {
		t.Fatalf("a floor held for a PG not in the map:\n%s", s)
	}
	c.node(10).Ctl.Table.Pools[0].PGs[0].Members[0].Disk = 7
	k.Floor.PG, k.Floor.Unreadable, k.Error = 0, true, "in doubt"
	s, _ = c.status().Explain("disk", "1")
	if d, _ := c.status().ExplainDoc("disk", "1"); !d.FloorUnnamed {
		t.Errorf("explain disk's document misses that the floor's PG no longer names the disk")
	}
	for _, want := range []string{" no longer names this disk, so its store drops the write once the PG activates an interval without it", "; its record failed to read when the store went to log it again, which it retries", "; its store has stopped, so nothing drops the write until it opens again\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
}

// A disk whose replay floor an unreadable held write keeps ten windows behind, its log refusing
// writes for room, raises a status item naming it, which its explain document lists (heldrot
// review F2): before, only explain disk said why, and status read healthy.
func TestAFloorHeldByAnUnreadableWriteRefusingWritesRaisesAStatusItem(t *testing.T) {
	c := newCluster(1)
	k := &c.node(1).Disks[0]
	k.Floor = ReplayFloor{Held: true, Gated: true, Unreadable: true, Pool: 1, PG: 0, AgeUs: 3_600_000_000, LagBytes: 640 << 20, WindowBytes: 64 << 20}
	k.LogFill.Refused, k.LogFill.RefusedAgeUs = chunkstore.RefusedRoom, 1
	st := c.status()
	d, _ := st.ExplainDoc("disk", "1")
	if !st.Fires("floor_held") || len(d.Now) == 0 || !strings.Contains(d.Now[0].Text, "record failing to read; its log last refused writes for room") {
		t.Fatalf("no status item names disk 1 while its floor is held and its log refuses writes:\n%s", st.Text())
	}
	k.Floor.LagBytes = 96 << 20
	if c.status().Fires("floor_held") {
		t.Fatal("a floor under two windows behind raises floor_held")
	}
}

// explain group control-plane prints the newest audit entries, which no command decoded before
// (auditlog).
func TestExplainControlPlaneGroupPrintsTheAuditLog(t *testing.T) {
	c := newCluster(1)
	c.node(10).Ctl.AuditLog = []AuditRecord{{Seq: 4, At: 1765188000, Command: "node maintenance", Args: "node-3 --for 1h", Operator: "alice"},
		{Seq: 5, At: 1765188060, Command: "disk lost", Args: "3", Note: "forced past: the last clean copy of 2 chunks"}}
	s, err := c.status().Explain("group", "control-plane")
	for _, want := range []string{
		"\naudit    4 at 2025-12-08 10:00:00 UTC by alice: node maintenance node-3 --for 1h\n",
		"\naudit    5 at 2025-12-08 10:01:00 UTC by an unnamed operator: disk lost 3; forced past: the last clean copy of 2 chunks\n",
	} {
		if err != nil || !strings.Contains(s, want) {
			t.Errorf("explain group control-plane lacks %q: %v\n%s", want, err, s)
		}
	}
}

// status -o json says whether the cluster map was read and, for a node not read, the CLI's
// sentence for why, so a JSON reader neither guesses what an empty mark means nor rewords it.
func TestStatusJSONGivesMapReadAndCantReach(t *testing.T) {
	st := degraded().status()
	i := slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == 2 })
	if n := st.Nodes[i]; !n.MapRead || n.Unreached == "" || n.Unreached != n.CantReach() {
		t.Fatalf("node-2 unread: map_read %v, cant_reach %q", n.MapRead, n.Unreached)
	}
	if n := st.Nodes[slices.IndexFunc(st.Nodes, func(n NodeStatus) bool { return n.Node == 1 })]; n.Unreached != "" {
		t.Fatalf("node-1 read: cant_reach %q", n.Unreached)
	}
}

// A disk's "if lost" names every PG it holds that is left with one clean copy or none once it is
// gone, not only those whose clean copy it is: in the golden cluster PG 1.1 keeps one clean copy,
// on disk 2, so losing disk 3 (down) or disk 1 (short) leaves it with one.
func TestOneCopyLeftNamesAPGAlreadyAtOneCleanCopy(t *testing.T) {
	st := degraded().status()
	for _, disk := range []string{"1", "2", "3"} {
		d, _ := st.ExplainDoc("disk", disk)
		if !slices.Contains(d.OneCopyLeft, PGName{1, 1}) {
			t.Errorf("explain disk %s: pgs_left_one_copy_if_lost %v lacks 1.1, which has one clean copy", disk, d.OneCopyLeft)
		}
		if s, _ := st.Explain("disk", disk); strings.Contains(s, "keeps two clean copies or more") {
			t.Errorf("explain disk %s says every PG keeps two clean copies while PG 1.1 has one:\n%s", disk, s)
		}
	}
}

// The control-plane group's document gives each voter read its progress, as a metadata group's
// does: with none, the group screen says every voter of a read, healthy control plane "not read:
// its node did not answer".
func TestControlPlaneGroupGivesEachVotersProgress(t *testing.T) {
	d, _ := newCluster(1).status().ExplainDoc("group", "control-plane")
	for _, vo := range d.Group.Voters {
		if !slices.ContainsFunc(d.Group.Replicas, func(r GroupReplica) bool { return r.ID == vo.ID && r.Progress != "" && r.Progress != "unknown" }) {
			t.Errorf("control-plane voter %d on node %d has no replica with its progress: %+v", vo.ID, vo.Node, d.Group.Replicas)
		}
	}
}

// Write amplification's verdict says what fill its figure matches, the disk's fill now, and advises
// write_limit 80% only for a disk whose limit lets it fill past that.
func TestWriteAmpAdvisesFromTheDisksFillAndLimit(t *testing.T) {
	for _, tc := range []struct {
		fill, limit, disk uint64
		verdict, want     string
		advice            bool
	}{
		{0, 20, 5400, "high", "past about 81% full (11.4 at 90%): the drive wears that many times faster than its data is written; it is 0% full now", false},
		{88, 90, 11000, "high", "; it is 88% full now and its write limit lets it reach 90%: a pool write_limit of 80% keeps it under about 4.5", true},
		{78, 80, 4500, "moderate", "between about 77% and 81% full", false},
		{50, 90, 2000, "low", "under about 77% full; it is 50% full now", false},
	} {
		d := DiskStatus{Blocks: 100, Fill: tc.fill, LogFill: LogFill{LimitBlocks: tc.limit}, Writes: LogWrites{Data: 1000, Disk: tc.disk}}
		_, verdict, why := d.writeAmp()
		if verdict != tc.verdict || !strings.Contains(why, tc.want) || strings.Contains(why, "write_limit") != tc.advice {
			t.Errorf("fill %d, limit %d, amplification %.1f: %s, %s", tc.fill, tc.limit, float64(tc.disk)/1000, verdict, why)
		}
	}
}

// A disk's verdict weighs its fill against its write limit, how fast it wears and what its loss
// leaves, not only its mark: an up disk 86% full of a 90% limit, at write amplification 6, whose
// loss leaves a PG with one clean copy, is not healthy.
func TestDiskVerdictWeighsFillWearAndIfLost(t *testing.T) {
	members := func(clean uint32) PGStatus {
		return PGStatus{Pool: 1, PG: 0, Replicas: 3, Clean: clean, Known: true, Health: map[bool]State{true: Degraded}[clean < 3],
			Members: []PGMember{{Disk: 1, Mark: "up"}, {Disk: 2, Mark: "up"}, {Disk: 3, Mark: "up"}}}
	}
	for _, tc := range []struct {
		name  string
		disk  DiskStatus
		clean uint32
		state State
		want  []string
	}{
		{"healthy", DiskStatus{Disk: 1, Mark: "up", Blocks: 100, Fill: 50, LogFill: LogFill{LimitBlocks: 90}}, 3, Healthy, nil},
		{"screens disk 1", DiskStatus{Disk: 1, Mark: "up", Blocks: 100, Fill: 86, LogFill: LogFill{LimitBlocks: 90}, Writes: LogWrites{Data: 10, Disk: 61}}, 2, Degraded,
			[]string{"near full: 86% live against its 90% write limit", "wears fast: write amplification 6.1", "if it fails, 1 PG left with one clean copy or none: 1.0"}},
		{"full", DiskStatus{Disk: 1, Mark: "up", Blocks: 100, Fill: 90, LogFill: LogFill{LimitBlocks: 90}}, 3, Unavailable,
			[]string{"full: 90% live, at its 90% write limit, so its pool refuses writes that add data"}},
		{"near full", DiskStatus{Disk: 1, Mark: "up", Blocks: 100, Fill: 86, LogFill: LogFill{LimitBlocks: 90}}, 3, Degraded, []string{"near full: 86% live against its 90% write limit"}},
		{"in maintenance", DiskStatus{Disk: 1, Mark: "up", Maintenance: true}, 3, Degraded, []string{"in maintenance"}},
		{"high amplification on little data", DiskStatus{Disk: 1, Mark: "up", Blocks: 1000, Writes: LogWrites{Data: 99, Disk: 990}}, 3, Healthy, nil},
		{"too hot", DiskStatus{Disk: 1, Mark: "up", OverTemperature: true}, 3, Degraded, []string{"outside its temperature thresholds, by the drive's own warning"}},
		{"failing, a short PG keeps its copy", DiskStatus{Disk: 1, Mark: "up", Failing: "3 media errors in the last day"}, 2, AtRisk, []string{"failing: 3 media errors in the last day", "if it fails, 1 PG left with one clean copy or none: 1.0"}},
		{"wearing out", DiskStatus{Disk: 1, Mark: "up", Health: DiskHealth{WearPercent: 90, WrittenBytes: 90, WrittenDayBytes: 1}}, 3, Healthy, []string{"reaches its wear rating in 10 days"}},
		{"failing", DiskStatus{Disk: 1, Mark: "up", Failing: "3 media errors in the last day"}, 3, Degraded, []string{"failing: 3 media errors in the last day"}},
		{"down", DiskStatus{Disk: 1, Mark: "down"}, 2, Degraded, []string{"down in the cluster map"}},
	} {
		st := &Status{PGs: []PGStatus{members(tc.clean)}, Pools: []PoolState{{Pool: 1, NearFull: true, Full: tc.name == "full"}}}
		d := tc.disk
		st.diskVerdict(&d)
		if d.State != tc.state || d.StateName != StateName(tc.state) || !slices.Equal(d.Concerns, tc.want) {
			t.Errorf("%s: %s (%d) %q, want %s %q", tc.name, d.StateName, d.State, d.Concerns, StateName(tc.state), tc.want)
		}
	}
}

// One fact has one severity: no disk's verdict is worse than the state status gives the same
// facts, over every rule's scenario and the facts a disk's verdict reads that no rule raises.
func TestNoDiskIsWorseThanItsCluster(t *testing.T) {
	disk := map[string]func(c *cluster){
		"write amplification 6": func(c *cluster) {
			d := &c.node(1).Disks[0]
			d.Blocks, d.Writes = 1000, LogWrites{Data: 500, Disk: 3000}
		},
		"draining": func(c *cluster) { c.node(10).Ctl.Disks[0].Drain = true },
	}
	for id := range scenarios {
		disk["rule "+id] = scenarios[id]
	}
	for name, set := range disk {
		c := newCluster(1)
		set(c)
		st := c.status()
		for _, d := range st.Disks {
			if d.State > st.State {
				t.Errorf("%s: disk %d is %s (%q) while status is %s: %+v", name, d.Disk, d.StateName, d.Concerns, st.Name, st.Now)
			}
		}
	}
}

// A group already without a majority says so, rather than that one more stopping would leave it
// without one.
func TestExplainGroupWithoutMajoritySaysSoAlready(t *testing.T) {
	c := newCluster(1)
	v := c.node(10).Ctl.Groups[1].Voters
	v[1].Disk, v[2].Disk = 8, 9
	st := c.status()
	d, _ := st.ExplainDoc("group", "2")
	if s, _ := st.Explain("group", "2"); d.Group == nil || !d.Group.NoMajority || !strings.Contains(s, "spare    none: it has no majority of its voters up already\n") {
		t.Fatalf("group 2 with 1 of 3 voters up:\n%s", s)
	}
}

// A disk's acknowledgment latency is the slowest any primary reports of it, since each primary
// measures only the writes it sends.
func TestDiskAckP99IsTheSlowestReport(t *testing.T) {
	c := newCluster(1)
	c.node(1).Disks[0].MemberAckUs = []Latency{{2, 300}, {3, 50}}
	c.node(3).Disks[0].MemberAckUs = []Latency{{2, 900}}
	st := c.status()
	for _, d := range st.Disks {
		if want := map[uint32]core.Tick{1: 0, 2: 900, 3: 50}[d.Disk]; d.AckP99Us != want {
			t.Errorf("disk %d: member_ack_p99_us %d, want %d", d.Disk, d.AckP99Us, want)
		}
	}
}

// A disk is not unhealthy for holding the copies its pool keeps: under rep2 every disk's loss
// leaves its PGs one clean copy, and under none, none, while every copy is clean.
func TestDiskVerdictTakesThePoolsCopiesAsHealthy(t *testing.T) {
	for _, replicas := range []uint32{1, 2} {
		p := PGStatus{Pool: 1, PG: 0, Replicas: replicas, Clean: replicas, Known: true}
		for disk := range replicas {
			p.Members = append(p.Members, PGMember{Disk: disk + 1, Mark: "up"})
		}
		st := &Status{PGs: []PGStatus{p}}
		d := DiskStatus{Disk: 1, Mark: "up"}
		st.diskVerdict(&d)
		if d.State != Healthy {
			t.Errorf("replicas %d, every copy clean: disk 1 %s %q", replicas, d.StateName, d.Concerns)
		}
	}
}

// An up disk whose node this collector did not read has no fill, errors or SMART behind its
// verdict, which says so; like node_unreached, that only informs.
func TestDiskVerdictOnAnUnreadNodeSaysSo(t *testing.T) {
	c := newCluster(1)
	c.unread = []uint32{3}
	for _, d := range c.status().Disks {
		if d.Disk == 3 && !slices.Equal(d.Concerns, []string{"not reported by its node: its fill, errors and SMART are not known"}) {
			t.Errorf("disk 3 on unread node-3: %s %q", d.StateName, d.Concerns)
		}
	}
}

// A drive past its rated endurance is not healthy, whether or not it was written in the last day.
func TestDiskVerdictPastItsWearRatingIsNotHealthy(t *testing.T) {
	for _, h := range []DiskHealth{{WearPercent: 100, WrittenBytes: 1 << 40}, {WearPercent: 104, WrittenBytes: 1 << 40, WrittenDayBytes: 1 << 30}} {
		st := &Status{}
		d := DiskStatus{Disk: 1, Mark: "up", Health: h}
		st.diskVerdict(&d)
		if d.State == Healthy || slices.ContainsFunc(d.Concerns, func(c string) bool { return strings.Contains(c, "in 0 days") }) {
			t.Errorf("wear %d%%, %d B written in the last day: %s %q", h.WearPercent, h.WrittenDayBytes, d.StateName, d.Concerns)
		}
	}
}

// A disk's verdict rates a fact as the rule that fires on it does: a failing disk is degraded
// (failing_disk), at risk only where a degraded PG needs its copy (failing_needed), and a disk at
// its write limit, once its pool is Full, unavailable for writes that add data (pool_full).
func TestDiskVerdictRatesAsTheRulesDo(t *testing.T) {
	healthy := PGStatus{Pool: 1, PG: 0, Replicas: 3, Clean: 3, Known: true,
		Members: []PGMember{{Disk: 1, Mark: "up"}, {Disk: 2, Mark: "up"}, {Disk: 3, Mark: "up"}}}
	for _, tc := range []struct {
		name string
		disk DiskStatus
		want State
	}{
		{"failing", DiskStatus{Disk: 1, Mark: "up", Failing: "3 media errors in the last day"}, Degraded},
		{"full", DiskStatus{Disk: 1, Mark: "up", Blocks: 100, Fill: 90, LogFill: LogFill{LimitBlocks: 90}}, Unavailable},
	} {
		st := &Status{PGs: []PGStatus{healthy}, Pools: []PoolState{{Pool: 1, Full: true}}}
		d := tc.disk
		st.diskVerdict(&d)
		if d.State != tc.want {
			t.Errorf("%s: %s %q, want %s", tc.name, d.StateName, d.Concerns, StateName(tc.want))
		}
	}
}

// A disk whose class its pool's disk_class change left out drains with no operator's drain, and its
// verdict and screen say so, naming both classes, rather than "target 0" with no reason.
func TestADiskOfAnotherClassSaysItDrainsForIt(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Pools[0].DiskClass, k.Disks[2].Class = "ssd", "hdd"
	st := c.status()
	why := `its class "hdd" is not pool 1's "ssd"`
	for _, d := range st.Disks {
		if want := map[bool]string{true: why}[d.Disk == 3]; d.ClassDrain != want || d.Drain || d.Disk == 3 && !slices.Contains(d.Concerns, "draining: "+why) {
			t.Errorf("disk %d: class_drain %q, drain %v, concerns %q", d.Disk, d.ClassDrain, d.Drain, d.Concerns)
		}
	}
	if s, _ := st.Explain("disk", "3"); !strings.Contains(s, "drain    under way: "+why+"\n") {
		t.Errorf("explain disk 3:\n%s", s)
	}
}

// A status build's disks beside 200 disks of a class no pool takes cost about one pass over the
// classed pool's table more than with no classed pool, not one pass per disk. Twenty builds are
// measured against twenty unclassed builds and passes, which allocate as much, in the process's CPU
// time with the collector off, so neither a runner that deschedules the test nor what the machine
// pays for fresh heap moves the ratio.
func TestDisksPassAClassedPoolsTableOnce(t *testing.T) {
	const n, pgs, reps = 200, 65536, 20
	k := &Ctl{Pools: []Pool{{Pool: 1, DiskClass: "ssd"}}, Table: Table{Pools: []PoolTable{{Pool: 1, PGs: make([]PG, pgs)}}}}
	for i := range k.Table.Pools[0].PGs {
		for j := range 3 {
			k.Table.Pools[0].PGs[i].Members = append(k.Table.Pools[0].PGs[i].Members, TableMember{Disk: uint32((i+j)%n + 1)})
		}
	}
	for i := range 2 * n {
		k.Disks = append(k.Disks, RecordedDisk{Disk: uint32(i + 1), Up: true, Class: map[bool]string{true: "ssd", false: "hdd"}[i < n]})
	}
	v := &view{ctl: k, table: &k.Table}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	ratio := math.Inf(1)
	var ds []DiskStatus
	for range 5 {
		k.Pools[0].DiskClass = ""
		start := testenv.CPUTime(t)
		on := 0
		for range reps {
			for _, e := range k.Table.Pools[0].PGs {
				for _, m := range e.Members {
					if m.Disk == 2*n {
						on++
					}
				}
			}
			ds = v.disks()
		}
		plain := testenv.CPUTime(t) - start
		k.Pools[0].DiskClass = "ssd"
		start = testenv.CPUTime(t)
		for range reps {
			ds = v.disks()
		}
		ratio = min(ratio, float64(testenv.CPUTime(t)-start)/float64(max(plain, time.Microsecond)))
		if on != 0 || len(ds) != 2*n || ds[2*n-1].ClassDrain != "" {
			t.Fatalf("%d members on an hdd disk, %d disks, the last %+v", on, len(ds), ds[2*n-1])
		}
	}
	if ratio > 8 {
		t.Fatalf("the disks beside %d disks of another class took %.0f times the CPU of one pass over the pool's table and a build with no classed pool", n, ratio)
	}
}

// Explain disk gives read repair's counts, the blocks no copy can give and the scrub's progress, and no line before it has anything to say.
func TestExplainDiskGivesRepairsAndTheScrubsProgress(t *testing.T) {
	c := newCluster(1)
	if s, _ := c.status().Explain("disk", "1"); strings.Contains(s, "\nrepairs ") || strings.Contains(s, "\nscrub ") {
		t.Fatalf("a disk with no repair or scrub:\n%s", s)
	}
	k := &c.node(1).Disks[0]
	k.Health.Repaired, k.Health.Unrepaired, k.Health.ScrubPasses, k.Health.ScrubBlocks, k.Health.ScrubAgeUs = 3, 2, 2, 4096, 1
	k.Health.UnrepairedChunks = []Chunk{{Volume: 1, Inode: 7, Index: 0}}
	s, _ := c.status().Explain("disk", "1")
	for _, want := range []string{"\nrepairs  3 bad blocks rewritten from another member's copy since it opened\n", "holds 2 blocks no copy can give, in chunk 0 of inode 0x7 of volume 1", "\nscrub    2 whole passes since it opened, the last ended at ", "; 4096 blocks read in this pass\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
	k.Health.Unrepaired = chunkstore.MaxUnrepaired
	if s, _ := c.status().Explain("disk", "1"); !strings.Contains(s, "holds 4096 or more blocks no copy can give") {
		t.Errorf("explain disk at the list's cap:\n%s", s)
	}
}

// Chunk slots a delete or an overwrite emptied wait for the replay floor to pass it, which on a
// disk with room takes about a replay window more log: explain disk says so whenever slots wait,
// not only once the floor is held past its window (fusebench: 128 slot segments stayed after a
// delete with nothing saying why).
func TestExplainDiskSaysSlotsWaitForTheReplayFloor(t *testing.T) {
	c := newCluster(1)
	k := &c.node(1).Disks[0]
	k.Floor = ReplayFloor{Slots: 3, WindowBytes: 64 << 20}
	s, _ := c.status().Explain("disk", "1")
	if want := "\nfloor    3 chunk slots wait for the replay floor: free after about 64.0 MiB more log (max_replay_bytes), or sooner once the store is short of room\n"; !strings.Contains(s, want) {
		t.Errorf("explain disk lacks %q:\n%s", want, s)
	}
	k.Floor.Slots = 0
	if s, _ := c.status().Explain("disk", "1"); strings.Contains(s, "\nfloor ") {
		t.Errorf("explain disk gives a floor line with no slot waiting and the floor within its window:\n%s", s)
	}
}

// A disk of a one-copy pool loses every PG it holds with it: "if lost" says so in a phrase rather
// than listing each PG as left with one clean copy or none.
func TestExplainDiskOfAOneCopyPoolSaysEveryPG(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Pools[0].Replicas, k.Pools[0].MinLive = 1, 1
	k.Table.Pools[0].Replicas, k.Table.Pools[0].MinLive = 1, 1
	for j := range k.Table.Pools[0].PGs {
		k.Table.Pools[0].PGs[j].Members = k.Table.Pools[0].PGs[j].Members[:1]
	}
	s, _ := c.status().Explain("disk", "1")
	if want := "\nif lost  every PG it holds (one copy)\n"; !strings.Contains(s, want) {
		t.Errorf("explain disk lacks %q:\n%s", want, s)
	}
}

// Explain disk's text gives what its -o json document gives: the items now naming the disk, and a
// writes line for a disk whose node does not report it or whose log wrote no data yet, as the
// disk page says.
func TestExplainDiskTextGivesItsDocumentsItems(t *testing.T) {
	c := newCluster(1)
	c.down(3, 1_000_000)
	st := c.status()
	d, _ := st.ExplainDoc("disk", "3")
	s, _ := st.Explain("disk", "3")
	if len(d.Now) == 0 {
		t.Fatal("no item now names down disk 3")
	}
	for _, it := range d.Now {
		if !strings.Contains(s, "\nnow      "+it.Text+"\n") {
			t.Errorf("explain disk 3 lacks the item %q:\n%s", it.Text, s)
		}
	}
	for disk, want := range map[string]string{
		"3": "\nwrites   not reported: its node was not read, or its report does not name it\n",
		"1": "\nwrites   not measured: its log has written no data since its store opened, or its node runs a release before the counters\n",
	} {
		if s, _ := st.Explain("disk", disk); !strings.Contains(s, want) {
			t.Errorf("explain disk %s lacks %q:\n%s", disk, want, s)
		}
	}
}

// Explain disk breaks its log's live blocks down by stream, with the MetaStore's Raft blobs among
// them, and gives its chunk slots in use and those emptied but not given back, once its node
// reports them.
func TestExplainDiskGivesItsStreamsAndSlots(t *testing.T) {
	c := newCluster(1)
	k := &c.node(1).Disks[0]
	if s, _ := c.status().Explain("disk", "1"); strings.Contains(s, "\nstreams ") || strings.Contains(s, "\nslots ") {
		t.Fatalf("explain disk gives streams or slots its node does not report:\n%s", s)
	}
	k.Segments = Segments{Free: 10, Used: 5, Slot: 2, Streams: [3]StreamUse{{"hot", 3, 900}, {"cold", 1, 200}, {"meta", 1, 40}},
		RaftBlobBlocks: 30, SlotsInUse: 20, SlotsPerSegment: 16, SlotsReleasing: 4}
	s, _ := c.status().Explain("disk", "1")
	for _, want := range []string{
		"\nstreams  hot 3 used, 900 live blocks; cold 1 used, 200 live blocks; meta 1 used, 40 live blocks; 30 live blocks of MetaStore Raft blobs among the chunk streams'\n",
		"\nslots    20 of 32 chunk slots in use, 16 a slot segment; 4 of them emptied and not given back yet\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("explain disk lacks %q:\n%s", want, s)
		}
	}
}

// A PG of a one-copy pool moving off a disk holds a second clean copy on its new member:
// losing the disk loses nothing of it, so "if lost" must not say it goes with the disk.
func TestExplainDiskOfAOneCopyPoolMidMoveKeepsTheNewCopy(t *testing.T) {
	c := newCluster(1)
	k := c.node(10).Ctl
	k.Pools[0].Replicas, k.Pools[0].MinLive = 1, 1
	k.Table.Pools[0].Replicas, k.Table.Pools[0].MinLive = 1, 1
	for j := range k.Table.Pools[0].PGs {
		k.Table.Pools[0].PGs[j].Members = k.Table.Pools[0].PGs[j].Members[:1]
	}
	pgs := k.Table.Pools[0].PGs
	pgs[0].Members = append(pgs[0].Members, TableMember{Disk: 2, Mark: "up"})
	st := c.status()
	if p := st.PGs[0]; p.Clean != 2 {
		t.Fatalf("PG 1.0 moving from disk 1 to disk 2 counts %d clean copies, want 2: %+v", p.Clean, p)
	}
	s, _ := st.Explain("disk", "1")
	d, _ := st.ExplainDoc("disk", "1")
	if strings.Contains(s, "every PG it holds (one copy)") || slices.Contains(d.OnlyCopy, PGName{1, 0}) {
		t.Errorf("explain disk 1 says PG 1.0 goes with it while disk 2 holds a clean copy (%v):\n%s", d.OnlyCopy, s)
	}
}

// peeringAfterUnfound is a cluster whose PG on node 2's first member peers again after a decision that left chunk
// {1 2 2} unfound at version 1.227, and that PG's name.
func peeringAfterUnfound() (*cluster, string) {
	c := newCluster(1)
	m := &c.node(2).Members[0]
	m.Active, m.State = false, "peering"
	m.UnfoundKept = []Listed{{Pool: 1, PG: m.PG, Chunk: Chunk{Volume: 1, Inode: 2, Index: 2}, Kept: 1<<32 | 227}}
	return c, fmt.Sprintf("1.%d", m.PG)
}

// status names a PG whose last decision left a chunk unfound, and its give-up, while it peers again; a PG peering
// with none leaves whether the data is safe unknown. Neither says "Data is safe" (#226).
func TestStatusNamesUnfoundAndUndecidedPGs(t *testing.T) {
	c, pg := peeringAfterUnfound()
	want := "PG " + pg + " has 1 unfound chunk no disk up can prove whole: bring back a disk that is off and may hold them, or if none is coming back, give them up, again if you did before, losing the writes after the newest copy left: rock-solid pg give-up " + strings.Replace(pg, ".", " ", 1) + "."
	if st := c.status(); !strings.Contains(st.Summary, want) {
		t.Errorf("status with an unfound chunk while peering says %q", st.Summary)
	}
	c.node(2).Members[0].UnfoundKept = nil
	if st := c.status(); !strings.Contains(st.Summary, "Whether the data is safe is not known: PG "+pg+" is peering, its copies not yet decided.") {
		t.Errorf("status while a PG peers says %q", st.Summary)
	}
}

// Regression (seeds 0 and 1 of TestStatusTellsTheTruthAcrossFaults): no voter leads, so none
// marks node 1's disk down once node 1 stops, and the collector cannot read node 1. The PGs whose
// primary is on its disk are unknown; the others' primaries still count node 1's copies clean.
// Whether the data is safe is not known.
func TestStatusSaysNothingSafeOfAPGWithAMemberUnread(t *testing.T) {
	c := newCluster(3)
	for _, f := range c.facts[:3] {
		f.Leader, f.Replicas[0].Leader, f.Replicas[0].Lease = nil, 0, false
	}
	c.unread = append(c.unread, 1)
	st := c.status()
	if !slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return !p.Known }) || !slices.ContainsFunc(st.PGs, func(p PGStatus) bool { return p.Known }) {
		t.Fatalf("the shape needs PGs known and unknown: %+v", st.PGs)
	}
	if !strings.Contains(st.Summary, "Whether the data is safe is not known: PG 1.0 has a member up in the cluster map on disk 1, which node-1 did not report to this collector.") {
		t.Errorf("status with node 1 unread and up in the map, no leader to mark it down, says %q", st.Summary)
	}
	c = newCluster(3)
	for _, f := range c.facts[:3] {
		f.Leader, f.Replicas[0].Leader, f.Replicas[0].Lease = nil, 0, false
	}
	f := c.node(1)
	f.Disks, f.Members, f.Unanswered = nil, nil, []uint32{1}
	if st := c.status(); strings.Contains(st.Summary, "Data is safe") {
		t.Errorf("status with disk 1's loop unanswered on node 1, up in the map, no leader to mark it down, says %q", st.Summary)
	}
}

// A node read without one of its disks, as after a restart whose store has not come back, leaves
// that disk's members no clean copy, while a leader that just took over has not marked it down.
func TestStatusCountsNoCleanCopyOnADiskItsReadNodeLeftOut(t *testing.T) {
	c := newCluster(3)
	c.node(1).Disks = nil
	st := c.status()
	if st.State == Healthy || strings.Contains(st.Summary, "Data is safe") {
		t.Errorf("status with node 1 read without disk 1, up in the map, says %d: %q", st.State, st.Summary)
	}
	s, err := st.Explain("pg", "1.0")
	if err != nil || !strings.Contains(s, "up, copy     not reported  no: its node answered without its disk") && !strings.Contains(s, "up, primary  not reported  no: its node answered without its disk") {
		t.Errorf("explain pg 1.0 with disk 1 unreported says %q, %v", s, err)
	}
}

// explain pg names the chunks the last decision left unfound, at the version it kept, while the PG peers again.
func TestExplainPGNamesUnfoundWhilePeering(t *testing.T) {
	c, pg := peeringAfterUnfound()
	s, err := c.status().Explain("pg", pg)
	want := "unfound  1 chunk no disk up can prove whole at the version kept as its last decision left them, before this peering; bring back a disk that is off and may hold it, or if none is coming back, give it up, again if you did before: rock-solid pg give-up " + strings.Replace(pg, ".", " ", 1) + "\n" +
		"         volume 1 inode 2 index 2, kept version 1.227\n"
	if err != nil || !strings.Contains(s, want) {
		t.Errorf("explain pg %s: %v\n%s", pg, err, s)
	}
}

// A status Healthy while a node is unread, its disk up in the map and its PGs clean by their
// primaries' word, says whether the data is safe is not known rather than every PG has all its
// copies (seeds 1267 and 1312 of TestStatusTellsTheTruthAcrossFaults read rosier after a node
// stopped).
func TestHealthySaysNothingSafeOfAPGWithAMemberUnread(t *testing.T) {
	c := newCluster(3)
	c.unread = append(c.unread, 1)
	st := c.status()
	if st.State != Healthy {
		t.Fatalf("the shape needs a healthy state: %d %q", st.State, st.Summary)
	}
	if !strings.HasPrefix(st.Summary, "Whether the data is safe is not known: PG 1.0 has a member up in the cluster map on disk 1, which node-1 did not report to this collector.") {
		t.Errorf("healthy status with node 1 unread says %q", st.Summary)
	}
}
