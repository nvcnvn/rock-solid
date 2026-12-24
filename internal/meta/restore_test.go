package meta

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// leaderGrace is how long a new leader waits for nodes that still talk to the one before, and a restore
// with it.
const leaderGrace = MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter + StepInterval

// A restore is refused while a node reports, since the replicas of the groups it drops would run
// on; once the node is silent past node_down_after it is answered when the map has committed, each
// data group replaced by an empty one over the same range under a new ID, which placement boots
// on the node's disk when it reports again.
func TestARestoreReplacesEveryDataGroupOnceNoNodeReports(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}}
	r.report(&node)
	r.run(StepInterval * 5)
	r.answers()
	old := r.h.Control().ShardMap().Groups[1]
	if len(old.Voters) != 1 {
		t.Fatalf("the first data group is %+v", old)
	}
	r.admin(1, Admin{Op: AdminRestore})
	if got := r.answers(); len(got[1]) != 1 || !strings.Contains(got[1][0].Refused, "nodes still report") {
		t.Fatalf("a restore while node 2 reports answered %+v", got)
	}
	r.run(leaderGrace)
	r.answers()
	r.admin(2, Admin{Op: AdminRestore})
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[2]) != 1 || got[2][0].Refused != "" {
		t.Fatalf("a restore with no node reporting answered %+v", got)
	}
	gs := r.h.Control().ShardMap().Groups
	if len(gs) != 2 || gs[0].ID != hostGroup || gs[1].ID != old.ID+1 || string(gs[1].Start) != string(old.Start) || len(gs[1].Voters) != 0 {
		t.Fatalf("the map after the restore is %+v", gs)
	}
	for range 10 {
		r.report(&node)
		var m core.Msg
		if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: 0x77}}}), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		r.recv(core.NodeID{Node: 2, Loop: 1}, m)
		r.run(StepInterval)
	}
	if g := r.h.Control().ShardMap().Groups[1]; len(g.Voters) != 1 || g.Voters[0].Node != 2 || g.Boot != 1 {
		t.Fatalf("once node 2 reports again the new group is %+v", g)
	}
}

// A map that drops the highest group keeps its ID as held, so a restore, by the leader that
// dropped it or the next, numbers its new groups past it, and no later map names it again: a node
// may still hold a replica of the dropped group.
func TestARestoreAfterTheHighestGroupWasDroppedHandsOutAnIDAboveIt(t *testing.T) {
	r := newCtlRun(t)
	three := twoGroups()
	three.Groups = append(three.Groups, Group{ID: 3, Start: []byte{SpaceFS}})
	if err := r.ctl.SetShardMap(three); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	two := &ShardMap{Groups: slices.Clone(r.ctl.ShardMap().Groups[:2])}
	if err := r.ctl.SetShardMap(two); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	two.Groups = append(slices.Clone(r.ctl.ShardMap().Groups), Group{ID: 3, Start: []byte{SpaceFS}})
	if err := r.ctl.SetShardMap(two); !errors.Is(err, ErrGroupID) {
		t.Fatalf("a map naming the dropped group 3 again was answered %v", err)
	}
	r.ctl = r.load(r.l)
	top, err := r.ctl.RestoreGroups(0)
	if err != nil || top != 3 {
		t.Fatalf("the restore answered %d, %v; want the dropped group's 3", top, err)
	}
	r.step(&ControlInputs{Now: r.now})
	if gs := r.ctl.ShardMap().Groups; len(gs) != 2 || gs[1].ID != 4 {
		t.Fatalf("the map after the restore is %+v, want group 2 replaced by group 4", gs)
	}
}

// A restore told to number its groups above an ID does, and the next numbers past those.
func TestARestoreNumbersItsGroupsAboveTheIDItIsGiven(t *testing.T) {
	r := newCtlRun(t)
	if err := r.ctl.SetShardMap(twoGroups()); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	for _, c := range [][2]uint64{{7, 8}, {3, 9}, {0, 10}} {
		r.ctl = r.load(r.l)
		if _, err := r.ctl.RestoreGroups(c[0]); err != nil {
			t.Fatal(err)
		}
		r.step(&ControlInputs{Now: r.now})
		if got := r.ctl.ShardMap().Groups[1].ID; got != c[1] {
			t.Fatalf("a restore above %d made group %d, want %d", c[0], got, c[1])
		}
	}
}

// A leader knows the running nodes from their reports alone, and a node that talks to the leader
// before it moves only MoveAfter later: a new leader refuses a restore until every node that runs
// has had the time to report, then for as long as one does.
func TestARestoreAskedOfANewLeaderIsRefusedWhileANodeRuns(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.restart(0)
	r.h = r.hs[0]
	r.lead()
	refused := func(request uint64) string {
		t.Helper()
		r.answers()
		r.admin(request, Admin{Op: AdminRestore})
		r.run(StepInterval * 5)
		got := r.answers()[request]
		if len(got) != 1 {
			t.Fatalf("the restore got answers %+v", got)
		}
		return got[0].Refused
	}
	if got := refused(1); !strings.Contains(got, ErrNewLeader.Error()) {
		t.Fatalf("a new leader that has heard no node answered a restore %q", got)
	}
	r.run(MoveAfter)
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}}
	r.report(&node)
	r.run(chunkstore.NodeDownAfter - 6*StepInterval)
	if got := refused(2); !strings.Contains(got, ErrNodesReport.Error()) {
		t.Fatalf("a leader that heard a node within node_down_after answered a restore %q", got)
	}
	r.run(leaderGrace)
	if got := refused(3); got != "" {
		t.Fatalf("a restore with no node running is refused: %s", got)
	}
}

// A new leader's wait before a restore is counted on both of its clocks, as a time daemon can slew
// CLOCK_BOOTTIME by up to 22.6%: it goes on until the slower one has passed it, and says how long.
func TestANewLeaderTakesARestoreOnceBothItsClocksPassedItsGrace(t *testing.T) {
	const grace = MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter
	for _, c := range []struct {
		rate float64
		left int
	}{{0.8, 3}, {1.2, 2}} {
		rate := c.rate
		r := newHostRun(t)
		r.lead()
		from, n := r.now, uint64(0)
		r.bootOf = func(int) core.Tick { return from + core.Tick(float64(r.now-from)*rate) }
		refusedAt := func(at core.Tick) string {
			r.run(from + at - r.now)
			r.answers()
			n++
			r.admin(n, Admin{Op: AdminRestore})
			r.run(StepInterval * 2)
			got := r.answers()[n]
			if len(got) != 1 {
				t.Fatalf("boot clock at rate %v: the restore got answers %+v", rate, got)
			}
			return got[0].Refused
		}
		boot := core.Tick(float64(grace) / rate)
		fast, slow := min(boot, grace), max(boot, grace)
		if got, want := refusedAt(fast+sec/2), fmt.Sprintf("%v: ask again in %d s", ErrNewLeader, c.left); got != want {
			t.Errorf("boot clock at rate %v: once the faster clock passed the grace a restore was answered %q, want %q", rate, got, want)
		}
		if got := refusedAt(slow + sec/2); got != "" {
			t.Errorf("boot clock at rate %v: once both clocks passed the grace a restore was refused: %s", rate, got)
		}
	}
}

// The restored metadata says which volumes are being deleted, so a restore ends every deletion the
// session table lists, durably and in the version that commits its map. A node that still holds a
// replica of a group the restore dropped names a volume by the old metadata and lists nothing; one
// that holds none lists it again, in a new round.
func TestARestoreEndsEveryVolumeDeletion(t *testing.T) {
	for _, c := range []struct {
		name  string
		plant sessionPlants
		want  string
	}{
		{"fixed", sessionPlants{}, ""},
		{"neg-restore-keeps-listing", sessionPlants{restoreKeepsListing: true}, "the restore left"},
		{"neg-restore-named-again", sessionPlants{oldNames: true}, "a node of the dropped group"},
	} {
		if err := restoreDeleting(t, c.plant); (err == nil) != (c.want == "") || err != nil && !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func restoreDeleting(t *testing.T, plant sessionPlants) error {
	r := newHostRun(t)
	r.lead()
	r.h.Control().plant = plant
	if s := r.start(core.NodeID{Node: 9}, 5); len(s) != 1 {
		t.Fatalf("the client's start answered %+v", s)
	}
	v := chunkstore.DeletingVolume{Pool: 1, Volume: 1}
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}, Deleting: []chunkstore.DeletingVolume{v, {Pool: 1, Volume: 2}}}
	table := func() *SessionTable { return r.h.Control().SessionTable() }
	hear := func(n int) {
		for range n {
			r.report(&node)
			r.run(StepInterval)
		}
	}
	hear(10)
	before := *table()
	if len(before.Deleting) != 2 {
		t.Fatalf("the control plane lists %+v", before.Deleting)
	}
	old := r.h.Control().ShardMap().Groups[1].ID
	r.run(DeadWait + leaderGrace)
	r.answers()
	r.admin(1, Admin{Op: AdminRestore})
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[1]) != 1 || got[1][0].Refused != "" {
		t.Fatalf("the restore answered %+v", got)
	}
	if got := table(); len(got.Deleting) != 0 || got.Version <= before.Version {
		return fmt.Errorf("the restore left version %d listing %+v, version %d before it %+v", got.Version, got.Deleting, before.Version, before.Deleting)
	}
	node.Replicas = []ReplicaReport{{Group: old, ID: 1}}
	hear(5)
	if got := table().Deleting; len(got) != 0 {
		return fmt.Errorf("a node of the dropped group %d had volumes listed: %+v", old, got)
	}
	r.restart(0)
	r.h = r.hs[0]
	r.lead()
	if got := table().Deleting; len(got) != 0 {
		t.Fatalf("a new leader reads %+v", got)
	}
	node.Replicas, node.Deleting = nil, node.Deleting[:1]
	hear(5)
	if got := table().Deleting; len(got) != 1 || got[0].Volume != 1 || got[0].Round <= before.Deleting[0].Round || got[0].Swept {
		t.Fatalf("a volume deleted after the restore is listed %+v, before it %+v", got, before.Deleting)
	}
	return nil
}

// listingRun is a ctlRun whose leader has committed twoGroups, fenced the one session it started and
// listed volume 1 as being deleted.
func listingRun(t *testing.T) *ctlRun {
	r := newCtlRun(t)
	if err := r.ctl.SetShardMap(twoGroups()); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	r.ctl.StartSession(3, 7)
	for first := r.sessStep().Started[0].ID; !r.fenced(first); r.sessStep() {
		r.tick(sec)
	}
	r.names(1)
	return r
}

// names has node 1, which holds replicas of groups, name volume v as being deleted, and commits what
// the leader makes of it.
func (r *ctlRun) names(v core.VolumeID, groups ...uint64) {
	nr := NodeReport{Node: 1, Meta: true, Opened: []OpenedDisk{{Device: devOf(1), Log: logOf(1)}}, Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: v}}}
	for _, g := range groups {
		nr.Replicas = append(nr.Replicas, ReplicaReport{Group: g, ID: 1})
	}
	for range 4 {
		r.heartbeat(&nr)
		if r.propose(&ControlInputs{Now: r.now, Leased: true}) {
			r.answer()
		}
	}
}

func (r *ctlRun) deleting() (vs []core.VolumeID) {
	for _, d := range r.ctl.SessionTable().Deleting {
		vs = append(vs, d.Volume)
	}
	return vs
}

// A node that stood still names volume 1, from the replica the restore drops, before the restore is
// staged or between that and its commit, whose answer the leader may lose: the volume the restore
// brought back stays unlisted.
func TestANameHeardBeforeARestoreCommitsListsNothing(t *testing.T) {
	for _, lose := range []bool{false, true} {
		for _, staged := range []bool{false, true} {
			r := newCtlRun(t)
			if err := r.ctl.SetShardMap(twoGroups()); err != nil {
				t.Fatal(err)
			}
			r.step(&ControlInputs{Now: r.now})
			r.ctl = r.load(r.l)
			old := r.ctl.ShardMap().Groups[1].ID
			nr := NodeReport{Node: 1, Meta: true, Opened: []OpenedDisk{{Device: devOf(1), Log: logOf(1)}}, Replicas: []ReplicaReport{{Group: old, ID: 1}}, Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 1}}}
			if !staged {
				r.heartbeat(&nr)
				r.now += leaderGrace
				r.ctl.begin(r.now)
				r.ctl.seen.Raw = r.now
			}
			if _, err := r.ctl.RestoreGroups(0); err != nil {
				t.Fatal(err)
			}
			if !r.propose(&ControlInputs{Now: r.now, Raw: r.now}) {
				t.Fatal("the restore was not proposed")
			}
			if staged {
				r.heartbeat(&nr)
			}
			r.lose = lose
			r.answer()
			r.names(1, old)
			if g := r.ctl.ShardMap().Groups[1].ID; g == old {
				t.Fatalf("answer lost %v, named once staged %v: the map still names group %d", lose, staged, g)
			}
			if d := r.deleting(); len(d) != 0 {
				t.Errorf("answer lost %v, named once staged %v: the restored volume is listed again", lose, staged)
			}
		}
	}
}

// A map change that is no restore ends no deletion.
func TestAMapChangeThatIsNoRestoreKeepsEveryDeletion(t *testing.T) {
	r := listingRun(t)
	before := r.ctl.SessionTable().Deleting[0]
	m := &ShardMap{Groups: append(slices.Clone(r.ctl.ShardMap().Groups), Group{ID: r.ctl.highestGroup() + 1, Start: []byte{SpaceFS}})}
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.names(1)
	if len(r.ctl.ShardMap().Groups) != 3 {
		t.Fatalf("the map is %+v", r.ctl.ShardMap())
	}
	if d := r.ctl.SessionTable().Deleting; len(d) != 1 || d[0].Round != before.Round {
		t.Fatalf("a map with one more group left the listing %+v, before it %+v", d, before)
	}
}

// A replica of a group past every one the map held is no restore's leftover: it is never deleted, so
// its node would otherwise never name a volume again.
func TestANodeWithAReplicaOfAGroupNoMapHeldStillNamesVolumes(t *testing.T) {
	r := listingRun(t)
	if r.names(2, r.ctl.highestGroup()+1); !slices.Equal(r.deleting(), []core.VolumeID{1, 2}) {
		t.Fatalf("volumes %v are listed, want 1 and 2", r.deleting())
	}
}

// A leader that has not read the newest session table ends no deletion over it: its restore fails its
// checks, and the next, over what it then reads, ends every deletion in a version past that table's.
func TestARestoreOverANewerSessionTableReadsItFirst(t *testing.T) {
	r := listingRun(t)
	stale, newer := r.load(r.l), r.ctl
	r.names(2)
	r.ctl = stale
	if _, err := r.ctl.RestoreGroups(0); err != nil {
		t.Fatal(err)
	}
	if !r.propose(&ControlInputs{Now: r.now}) {
		t.Fatal("the restore was not proposed")
	}
	if a := r.answer(); a.Err != nil || a.Result.FailedCheck < 0 {
		t.Fatalf("a restore over an older session table answered %+v", a)
	}
	r.step(&ControlInputs{Now: r.now})
	if got, was := r.ctl.SessionTable(), newer.SessionTable(); len(got.Deleting) != 0 || got.Version <= was.Version {
		t.Fatalf("the restore left version %d listing %+v, version %d before it", got.Version, got.Deleting, was.Version)
	}
}

// A restore's end of a deletion is a newer session table by itself: with no session left to fence, no
// other commit raises the version, and a node that stood still takes only a newer one.
func TestARestoresEndOfADeletionRaisesTheTablesVersion(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	node := NodeReport{Node: 2, Meta: true, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20, Loop: 1}}, Deleting: []chunkstore.DeletingVolume{{Pool: 1, Volume: 1}}}
	for range 10 {
		r.report(&node)
		r.run(StepInterval)
	}
	r.run(leaderGrace)
	before := *r.h.Control().SessionTable()
	if len(before.Deleting) != 1 {
		t.Fatalf("the control plane lists %+v", before.Deleting)
	}
	r.answers()
	r.admin(1, Admin{Op: AdminRestore})
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[1]) != 1 || got[1][0].Refused != "" {
		t.Fatalf("the restore answered %+v", got)
	}
	if got := r.h.Control().SessionTable(); len(got.Deleting) != 0 || got.Version <= before.Version {
		t.Fatalf("the restore left version %d listing %+v, version %d before it", got.Version, got.Deleting, before.Version)
	}
}

// A purger of a dropped group is refused by a store whose session table names a higher group as the lowest
// whose purger may free. A restore makes that table a new version though no volume was being deleted and no
// client ever started a session, as a node takes only a newer one, and a new leader sends the same.
func TestARestoresSessionTableEndsThePurgersOfTheGroupsItDropped(t *testing.T) {
	for _, sessions := range []bool{false, true} {
		r := newHostRun(t)
		r.lead()
		if sessions {
			if s := r.start(core.NodeID{Node: 9}, 5); len(s) != 1 {
				t.Fatalf("the client's start answered %+v", s)
			}
		}
		r.run(DeadWait + leaderGrace)
		before, old := r.h.Control().storageTable(), r.h.Control().ShardMap().Groups[1].ID
		if before.Purgers != old || len(before.Deleting) != 0 {
			t.Fatalf("sessions %v: before the restore storage nodes hold %+v, the map's group is %d", sessions, before, old)
		}
		r.answers()
		r.admin(1, Admin{Op: AdminRestore})
		r.run(StepInterval * 5)
		if got := r.answers(); len(got[1]) != 1 || got[1][0].Refused != "" {
			t.Fatalf("sessions %v: the restore answered %+v", sessions, got)
		}
		check := func(when string) {
			t.Helper()
			if got := r.h.Control().storageTable(); got.Version <= before.Version || got.Next < before.Next || got.Purgers <= old || got.Purgers != r.h.Control().ShardMap().Groups[1].ID {
				t.Errorf("sessions %v: %s storage nodes hold %+v, before the restore of group %d %+v", sessions, when, got, old, before)
			}
		}
		check("after the restore")
		r.restart(0)
		r.h = r.hs[0]
		r.lead()
		check("under a new leader")
	}
}

// The lowest group is not always the map's first: a group that split off or was moved in may lie before one of a lower ID.
func TestTheSessionTableNamesTheLowestDataGroup(t *testing.T) {
	c := &Control{smap: ShardMap{Groups: []Group{{ID: 1}, {ID: 7}, {ID: 4}, {ID: 9}}}}
	if got := c.storageTable().Purgers; got != 4 {
		t.Errorf("purgers of groups below %d are ended, want 4", got)
	}
	c.smap.Groups = c.smap.Groups[:1]
	if got := c.storageTable().Purgers; got != 0 {
		t.Errorf("with no data group purgers of groups below %d are ended", got)
	}
}

// A node behind the committed session table, as one that stood still through a restore is, is sent that table
// ahead of any placement table: at its fetch, whether the leader heard its heartbeat or not, and with the
// delta of a commit. One that holds it is sent the placement table alone.
func TestANodeIsSentNoPlacementTableAheadOfTheSessionTable(t *testing.T) {
	for _, planted := range []bool{false, true} {
		r := newHostRun(t)
		r.lead()
		c := r.h.Control()
		c.plant.tableFirst = planted
		if s := r.start(core.NodeID{Node: 9}, 5); len(s) != 1 {
			t.Fatalf("the client's start answered %+v", s)
		}
		r.run(DeadWait + leaderGrace)
		if c.SessionTable().Version == 0 {
			t.Fatal("the client's session was not fenced")
		}
		kinds := func(to core.NodeID) (ks []byte) {
			for _, a := range r.sent {
				if _, k, _, _ := Peek(&a.Msg); a.Peer == to && (k == KindSessions || k == KindTable || k == KindDelta) {
					ks = append(ks, k)
				}
				free(&core.Context{Pool: r.pool}, &a.Msg)
			}
			r.sent = r.sent[:0]
			return ks
		}
		fetch := func(from core.NodeID) []byte {
			var m core.Msg
			if err := EncodeTableFetch(r.pool, hostGroup, &m); err != nil {
				t.Fatal(err)
			}
			r.recv(from, m)
			return kinds(from)
		}
		first := []byte{KindSessions, KindTable}
		if planted {
			first = first[1:]
		}
		if ks := fetch(core.NodeID{Node: 77}); !slices.Equal(ks, first) {
			t.Errorf("planted %v: the fetch of a node not heard is answered with kinds %#x, want %#x", planted, ks, first)
		}
		r.report(&NodeReport{Node: hostNode.Node, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20}}})
		if ks := kinds(hostNode); len(ks) == 0 || ks[0] != KindSessions {
			t.Errorf("planted %v: the heartbeat of a node behind is answered with kinds %#x", planted, ks)
		}
		if ks := fetch(hostNode); !slices.Equal(ks, first) {
			t.Errorf("planted %v: the fetch of a node behind is answered with kinds %#x, want %#x", planted, ks, first)
		}
		r.run(StepInterval * 3)
		if err := c.SetPool(1, spec(1, 1), []chunkstore.Disk{{ID: 1, Node: hostNode.Node, Blocks: 1 << 20}}); err != nil {
			t.Fatal(err)
		}
		kinds(hostNode)
		r.run(StepInterval * 3)
		ks := kinds(hostNode)
		if delta := slices.Index(ks, KindDelta); delta < 0 || slices.Contains(ks[:delta], KindSessions) == planted {
			t.Errorf("planted %v: with a commit's delta a node behind is sent kinds %#x", planted, ks)
		}
		r.report(&NodeReport{Node: hostNode.Node, Sessions: c.SessionTable().Version, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20}}})
		kinds(hostNode)
		if ks := fetch(hostNode); !slices.Equal(ks, []byte{KindTable}) {
			t.Errorf("planted %v: the fetch of a node that holds the session table is answered with kinds %#x", planted, ks)
		}
	}
}

// A leader whose buffers are all out sends a node behind the committed session table neither that table, which
// needs one, nor a placement table or delta, which would fit a message without: the node would lead placement
// groups again without having heard of a restore. Once a buffer is free its fetch is answered with both.
func TestANodeIsSentNeitherTableWhileTheSessionTableHasNoBuffer(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	if s := r.start(core.NodeID{Node: 9}, 5); len(s) != 1 {
		t.Fatalf("the client's start answered %+v", s)
	}
	r.run(DeadWait + leaderGrace)
	for n := range uint64(core.MaxInlineMsg / 2) {
		var m core.Msg
		if err := EncodeSessionStart(r.pool, hostGroup, 6+n, &m); err != nil {
			t.Fatal(err)
		}
		r.recv(core.NodeID{Node: 9}, m)
	}
	r.run(StepInterval * 3)
	r.report(&NodeReport{Node: hostNode.Node, Opened: []OpenedDisk{{Device: 1, Log: 0x77, Blocks: 1 << 20}}})
	kinds := func() (ks []byte) {
		for _, a := range r.sent {
			if _, k, _, _ := Peek(&a.Msg); a.Peer == hostNode && (k == KindSessions || k == KindTable || k == KindDelta) {
				ks = append(ks, k)
			}
			free(&core.Context{Pool: r.pool}, &a.Msg)
		}
		r.sent = r.sent[:0]
		return ks
	}
	kinds()
	fetch := func() []byte {
		var m core.Msg
		if err := EncodeTableFetch(r.pool, hostGroup, &m); err != nil {
			t.Fatal(err)
		}
		r.recv(hostNode, m)
		return kinds()
	}
	commit := func() []byte {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			r.h.cout.Push, r.h.cout.Tables = true, append(r.h.cout.Tables, hostNode.Node)
			r.h.handOut(ctx, out)
			r.h.cout.Push, r.h.cout.Tables = false, r.h.cout.Tables[:0]
		})
		r.drain()
		return kinds()
	}
	if v := r.h.Control().SessionTable().Version; v == 0 || !r.h.Control().sessionsBehind(hostNode.Node) {
		t.Fatalf("the node is not behind the session table, version %d", v)
	}
	var out []core.IOBuf
	for {
		b, err := r.pool.Alloc(core.BlockSize)
		if err != nil {
			break
		}
		out = append(out, b)
	}
	if ks := fetch(); len(ks) != 0 {
		t.Errorf("without a buffer the fetch of a node behind is answered with kinds %#x", ks)
	}
	if ks := commit(); len(ks) != 0 {
		t.Errorf("without a buffer a node behind is sent kinds %#x with a commit", ks)
	}
	for _, b := range out {
		r.pool.Free(b)
	}
	if ks := fetch(); !slices.Equal(ks, []byte{KindSessions, KindTable}) {
		t.Errorf("with buffers the fetch of a node behind is answered with kinds %#x", ks)
	}
	if ks := commit(); !slices.Equal(ks, []byte{KindSessions, KindDelta, KindTable}) {
		t.Errorf("with buffers a node behind is sent kinds %#x with a commit", ks)
	}
}
