package meta

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// replace hands the Control on host l the operator's replacement, as request, of the voter on node
// f with replica x on its node, and runs the group until the operator is answered.
func (r *hostRun) replace(l int, request uint64, f uint32, x uint64) (AdminAnswer, bool) {
	r.t.Helper()
	return r.command(l, request, Admin{Op: AdminReplaceVoter, Node: f, Voter: Replica{ID: x, Node: voterNode(x).Node}, Addr: fmt.Sprintf("10.0.0.%d:7000", x)})
}

// command hands the Control on host l the operator's command a, as request, and runs the group
// until the operator is answered.
func (r *hostRun) command(l int, request uint64, a Admin) (AdminAnswer, bool) {
	r.t.Helper()
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, request, &a, &m); err != nil {
		r.t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	for range 300 {
		if an := r.answers()[request]; len(an) > 0 {
			return an[0], true
		}
		r.run(StepInterval)
	}
	return AdminAnswer{}, false
}

// refused fails unless the answer refused the command for why.
func refused(t *testing.T, an AdminAnswer, ok bool, why string) {
	t.Helper()
	if !ok || !strings.Contains(an.Refused, why) {
		t.Fatalf("answered %v, %+v; want a refusal: %s", ok, an, why)
	}
}

// TestCtlVoterReplaced: of A, B and C, C's disk is lost; replacing it is refused until the group
// fences C, then takes D, which starts after, on an empty disk with no configuration, and whose
// address every voter holds; the command resent once it committed is taken again, and an operator's
// correction of D's address reaches every voter. B's disk is lost next: A and D lead and fence it, and it
// is replaceable in turn, by a voter whose ID the group never handed out.
func TestCtlVoterReplaced(t *testing.T) {
	r := newHostGroupWith(t, 5, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.fresh[4], r.leasing, r.failing = true, true, true, true
	})
	r.lose(3, 42)
	r.lose(4, 44)
	l := r.controlled()
	c := (l + 1) % 3
	b := 3 - l - c
	nodeC, nodeB := voterNode(uint64(c)+1).Node, voterNode(uint64(b)+1).Node
	an, ok := r.replace(l, 1, nodeC, 4)
	refused(t, an, ok, "is not fenced")
	r.lose(c, 41)
	r.ask0(c)
	if _, err := r.asks[c].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("C, on a new log: %v", err)
	}
	if !r.fenceCommits(l, nodeC) {
		t.Fatal("the group never fenced C")
	}
	if an, ok := r.replace(l, 2, nodeC, 4); !ok || an.Refused != "" {
		t.Fatalf("replacing the fenced C: answered %v, %+v", ok, an)
	}
	r.ask0(3)
	plan := sorted([]uint64{uint64(l) + 1, uint64(b) + 1, 4})
	for range 600 {
		if r.run(StepInterval); r.applies(l, plan...) && r.applies(3, plan...) {
			break
		}
	}
	if !r.applies(l, plan...) || !r.applies(3, plan...) {
		t.Fatalf("the group never applied %v; D started %v", plan, r.hs[3] != nil)
	}
	for _, i := range []int{l, b, 3} {
		if addr := r.hs[i].VoterAddr(voterNode(4).Node); addr.String() != "10.0.0.4:7000" {
			t.Fatalf("host %d holds D's address %v", i, addr)
		}
	}
	if an, ok := r.replace(r.controlled(), 2, nodeC, 4); !ok || an.Refused != "" {
		t.Fatalf("the replacement resent once committed: answered %v, %+v", ok, an)
	}
	if an, ok := r.command(r.controlled(), 5, Admin{Op: AdminVoterAddr, Node: voterNode(4).Node, Addr: "10.0.0.14:7000"}); !ok || an.Refused != "" {
		t.Fatalf("correcting D's address: answered %v, %+v", ok, an)
	}
	for k := 0; ; k++ {
		held := 0
		for _, i := range []int{l, b, 3} {
			if addr := r.hs[i].VoterAddr(voterNode(4).Node); addr.String() == "10.0.0.14:7000" {
				held++
			}
		}
		if held == 3 {
			break
		}
		if k == 100 {
			t.Fatalf("%d voters hold D's corrected address", held)
		}
		r.run(StepInterval)
	}
	r.lose(b, 43)
	r.ask0(b)
	r.run(4 * AskInterval)
	if _, err := r.asks[b].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("B, on a new log: %v, waiting %v", err, r.asks[b].Waiting(nil))
	}
	l = r.controlled()
	if !r.fenceCommits(l, nodeB) {
		t.Fatal("A and D never fenced B")
	}
	an, ok = r.replace(l, 3, nodeB, 4)
	refused(t, an, ok, "give the new voter a node ID never used")
	if an, ok := r.replace(l, 4, nodeB, 5); !ok || an.Refused != "" {
		t.Fatalf("replacing the fenced B: answered %v, %+v", ok, an)
	}
}

// A voter marked for maintenance loses its disk and is replaced: its mark ends once it is a voter no more, long before its time,
// since a node out of the group has nothing to maintain and the operator's end of its mark is refused.
func TestAReplacedVotersMarkEnds(t *testing.T) {
	r := newHostGroupWith(t, 4, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.leasing, r.failing = true, true, true
	})
	r.lose(3, 42)
	l := r.controlled()
	r.run(5_000_000)
	c := (l + 1) % 3
	node := voterNode(uint64(c) + 1).Node
	if an, ok := r.command(l, 1, Admin{Op: AdminMaintenance, Node: node, For: 600_000_000}); !ok || an.Refused != "" {
		t.Fatalf("the mark: answered %v, %+v", ok, an)
	}
	r.lose(c, 41)
	r.ask0(c)
	if !r.fenceCommits(l, node) {
		t.Fatal("the group never fenced the voter")
	}
	if got := r.hs[l].Control().VotersMaintained(nil); !slices.Equal(got, []uint32{node}) {
		t.Fatalf("maintained %v while the marked voter waits for its replacement, want node %d", got, node)
	}
	if an, ok := r.replace(l, 2, node, 4); !ok || an.Refused != "" {
		t.Fatalf("the replacement: answered %v, %+v", ok, an)
	}
	r.ask0(3)
	plan := sorted([]uint64{uint64(l) + 1, uint64(3-l-c) + 1, 4})
	for range 600 {
		if r.run(StepInterval); r.applies(l, plan...) {
			break
		}
	}
	r.run(5_000_000)
	if at := r.controlled(); at != l || !r.applies(l, plan...) {
		t.Fatalf("host %d leads, not %d, or the group never applied %v", at, l, plan)
	}
	if got := r.hs[l].Control().VotersMaintained(nil); len(got) != 0 {
		t.Fatalf("maintained %v, whose voter was replaced", got)
	}
}

// TestCtlReplacementWaitsForARemovedVotersDeletion: C, which a plan removed, waits to be deleted
// while it holds the only record of a voter; replacing a fenced voter meanwhile is refused, so no
// two removed voters each wait on the other's records.
func TestCtlReplacementWaitsForARemovedVotersDeletion(t *testing.T) {
	r, deleted := deleteUnrecorded(t, false, false, false)
	if deleted {
		t.Fatal("C was deleted holding the only record of a voter")
	}
	l := r.controlled()
	r.hs[l].Control().fence([]uint32{voterNode(4).Node})
	if !r.fenceCommits(l, voterNode(4).Node) {
		t.Fatal("the group never fenced D")
	}
	an, ok := r.replace(l, 1, voterNode(4).Node, 5)
	refused(t, an, ok, "awaits its deletion")
}

// TestAReplacementTakenBesideAPendingCommitKeepsItsReplicaIDs: replaceVoter builds its plan from
// the committed shard map while the Control's Txn moving a data group's voter is pending; once
// that commits and the moved voter's disk is lost too, the next commit must not hand the moved
// voter's replica ID to another disk. Refusing the replacement while a commit is pending passes too
// (review replace6 B1).
func TestAReplacementTakenBesideAPendingCommitKeepsItsReplicaIDs(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 3
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(in)
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	r.lostDisk(r.ctl.smap.Groups[1].Voters[0].Disk)
	if !r.propose(in) {
		t.Fatal("no move proposed")
	}
	if err := h.replaceVoter(103, Replica{ID: 4, Node: 104}, "10.0.0.4:7000"); err != nil {
		t.Fatal(err)
	}
	if a := r.answer(); a.Err != nil || a.Result.FailedCheck >= 0 {
		t.Fatalf("the move answered %+v", a)
	}
	r.c.agree()
	moved := r.ctl.smap.Groups[1]
	for _, v := range moved.Voters {
		if v.ID == moved.LastID {
			r.lostDisk(v.Disk)
		}
	}
	r.step(in)
	next := r.ctl.smap.Groups[1]
	for _, v := range next.Voters {
		for _, o := range moved.Voters {
			if v.ID == o.ID && v != o {
				t.Fatalf("data group replica %d was %+v, is now %+v: the plan the replacement staged put the map from before the move back", v.ID, o, v)
			}
		}
	}
	if done, _ := r.ctl.replaced(1, 103, Replica{ID: 4, Node: 104}); !done {
		t.Fatalf("the replacement never committed: %+v", r.ctl.smap.Groups[0])
	}
}

// TestCtlReplacementRefusesAnIDTheGroupHandedOut: a new voter on a node no voter had is refused
// while its replica ID is at or below the group's last one, or not its node's as the voters' are,
// or its address is no host:port, or its node is a storage node's, and taken otherwise.
func TestCtlReplacementRefusesAnIDTheGroupHandedOut(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 9
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.heartbeat(&NodeReport{Node: 112, Meta: true, Opened: []OpenedDisk{{Device: devOf(112), Log: logOf(112)}}})
	r.step(&ControlInputs{Disks: disks(0, 1, 2)})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 5, Node: 105}, "10.0.0.5:7000"); err == nil || !strings.Contains(err.Error(), "never used") {
		t.Fatalf("replica 5, at or below last ID 9: %v", err)
	}
	for _, c := range []struct {
		x         Replica
		addr, why string
	}{{Replica{ID: 11, Node: 110}, "10.0.0.10:7000", "replica ID is its node ID"}, {Replica{ID: 10, Node: 110}, "10.0.0.10", "address"},
		{Replica{ID: 12, Node: 112}, "10.0.0.12:7000", "storage node's"}} {
		if err := h.replaceVoter(103, c.x, c.addr); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Fatalf("%+v at %q: %v; want a refusal: %s", c.x, c.addr, err, c.why)
		}
	}
	if err := h.replaceVoter(103, Replica{ID: 10, Node: 110}, "10.0.0.10:7000"); err != nil {
		t.Fatalf("replica 10, above last ID 9: %v", err)
	}
}

// lostDisk fails disk id and declares it lost, as the operator does.
func (r *ctlRun) lostDisk(id uint32) {
	r.t.Helper()
	r.fail(id)
	if err := r.ctl.Lost(r.now, id); err != nil {
		r.t.Fatal(err)
	}
}

// A restore taken while a replacement's commit is pending keeps the replacement: the map it
// stages over the committed one does not put the control-plane group from before it back.
func TestARestoreTakenBesideAPendingReplacementKeepsIt(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 3
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(in)
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	r.now += leaderGrace
	r.ctl.begin(r.now)
	if err := h.replaceVoter(103, Replica{ID: 4, Node: 104}, "10.0.0.4:7000"); err != nil {
		t.Fatal(err)
	}
	if !r.propose(&ControlInputs{Now: r.now, Raw: r.now}) {
		t.Fatal("the replacement was not proposed")
	}
	r.ctl.begin(r.now)
	if _, err := r.ctl.RestoreGroups(0); err != nil {
		t.Fatal(err)
	}
	if a := r.answer(); a.Err != nil || a.Result.FailedCheck >= 0 {
		t.Fatalf("the replacement answered %+v", a)
	}
	r.c.agree()
	if done, _ := r.ctl.replaced(1, 103, Replica{ID: 4, Node: 104}); !done {
		t.Fatalf("the replacement never committed: %+v", r.ctl.smap.Groups[0])
	}
	r.step(&ControlInputs{Now: r.now})
	if g := r.ctl.smap.Groups[0]; g.LastID != 4 || !slices.Contains(g.Voters, Replica{ID: 4, Node: 104}) {
		t.Fatalf("after the restore the control-plane group is %+v: the restore put the replaced voter back", g)
	}
}

// TestAReplacementIsStagedThenItsAddressCommits: the facts read a replacement staged with the new
// voter's address, then, once it commits, none staged and the address committed.
func TestAReplacementIsStagedThenItsAddressCommits(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 3
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 4, Node: 104}, "10.0.0.4:7000"); err != nil {
		t.Fatal(err)
	}
	staged, addr, ok := r.ctl.StagedReplacement(nil)
	if want := []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 4, Node: 104}}; !ok || !slices.Equal(staged, want) || addr != "10.0.0.4:7000" {
		t.Fatalf("staged %v %q %v, want %v at 10.0.0.4:7000", staged, addr, ok, want)
	}
	if !r.propose(&ControlInputs{Now: r.now}) {
		t.Fatal("the replacement was not proposed")
	}
	if a := r.answer(); a.Err != nil || a.Result.FailedCheck >= 0 {
		t.Fatalf("the replacement answered %+v", a)
	}
	r.c.agree()
	var addrs []string
	r.ctl.EachVoterAddr(func(node uint32, addr string) { addrs = append(addrs, fmt.Sprintf("%d=%s", node, addr)) })
	if _, _, ok := r.ctl.StagedReplacement(nil); ok || !slices.Equal(addrs, []string{"104=10.0.0.4:7000"}) {
		t.Fatalf("once committed: staged %v, addresses %v", ok, addrs)
	}
}

// A removed voter's last report outlives node_down_after: silent for good, the voter on node 105
// still awaits its deletion, so status lists it with its report's time and a replacement is refused;
// once the committed state holds it deleted, the report is dropped and the replacement taken.
func TestARemovedVoterSilentPastNodeDownAfterAwaitsItsDeletion(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 5
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	r.ctl.VoterReport(1, 105, 0, []ReplicaReport{{Group: 1, ID: 5, ConfIndex: 7, Joint: true, Removed: true, Voters: []uint64{1, 2, 3}}})
	r.ctl.begin(1 + 3*chunkstore.NodeDownAfter)
	type seen struct {
		node  uint32
		heard core.Tick
	}
	var removed []seen
	r.ctl.EachRemovedVoter(func(node uint32, _ uint64, heard core.Tick, _ bool) { removed = append(removed, seen{node, heard}) })
	if !slices.Equal(removed, []seen{{105, 1}}) {
		t.Fatalf("the silent removed voter is listed as %v, want node 105 heard at 1", removed)
	}
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000"); err == nil || !strings.Contains(err.Error(), "awaits its deletion") {
		t.Fatalf("a replacement while the silent removed voter awaits its deletion: %v", err)
	}
	r.ctl.voterSets.deleted = []uint32{105}
	r.ctl.begin(2 + 3*chunkstore.NodeDownAfter)
	removed = removed[:0]
	r.ctl.EachRemovedVoter(func(node uint32, _ uint64, heard core.Tick, _ bool) { removed = append(removed, seen{node, heard}) })
	if len(removed) != 0 {
		t.Fatalf("a deleted voter is still listed removed: %v", removed)
	}
	if err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000"); err != nil {
		t.Fatalf("once the removed voter is deleted: %v", err)
	}
}

// An operator corrects the address a replacement gave D, node 104: a voter the plan names with a
// committed address is taken, a resend of the committed one answers success, and a voter with no
// committed address, one the plan does not name, an address that is no host:port, and a change
// while another is staged are refused, as is a replacement while one is. A voter's address leaves
// the record once the record holds it deleted.
func TestAVoterAddressIsCorrectedAndADeletedVotersDropped(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 3
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 4, Node: 104}, "10.0.0.4:7000"); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	addrs := func() (out []string) {
		r.ctl.EachVoterAddr(func(node uint32, addr string) { out = append(out, fmt.Sprintf("%d=%s", node, addr)) })
		return out
	}
	for _, c := range []struct {
		node      uint32
		addr, why string
	}{{101, "10.0.0.1:7000", "holds no address"}, {103, "10.0.0.3:7000", "not a voter"}, {104, "10.0.0.14", "address"}} {
		if err := r.ctl.setVoterAddr(1, c.node, c.addr); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Fatalf("node %d at %q: %v; want a refusal: %s", c.node, c.addr, err, c.why)
		}
	}
	if err := r.ctl.setVoterAddr(1, 104, "10.0.0.4:7000"); err != nil || r.ctl.stagedAddr != nil {
		t.Fatalf("the committed address again: %v, staged %v", err, r.ctl.stagedAddr)
	}
	if err := r.ctl.setVoterAddr(1, 104, "10.0.0.14:7000"); err != nil {
		t.Fatal(err)
	}
	if err := r.ctl.setVoterAddr(1, 104, "10.0.0.24:7000"); err == nil || !strings.Contains(err.Error(), "staged") {
		t.Fatalf("a second change while one is staged: %v", err)
	}
	if err := h.replaceVoter(102, Replica{ID: 5, Node: 105}, "10.0.0.5:7000"); err == nil || !strings.Contains(err.Error(), "address change is staged") {
		t.Fatalf("a replacement while an address change is staged: %v", err)
	}
	r.step(&ControlInputs{Now: r.now})
	if got := addrs(); r.ctl.stagedAddr != nil || !slices.Equal(got, []string{"104=10.0.0.14:7000"}) {
		t.Fatalf("once committed: staged %v, addresses %v", r.ctl.stagedAddr, got)
	}
	r.ctl.voterDeleted(104)
	r.step(&ControlInputs{Now: r.now})
	if got := addrs(); len(got) != 0 || !slices.Equal(r.ctl.voterSets.deleted, []uint32{104}) {
		t.Fatalf("once 104 is deleted: addresses %v, deleted %v", got, r.ctl.voterSets.deleted)
	}
}

// A voter replaced for a lost disk stays fenced and never runs again, so it is never committed
// deleted: node 104, replaced so, holds back no later replacement, here of node 103, before or
// after a failover.
func TestAVoterReplacedForALostDiskHoldsBackNoLaterReplacement(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 5
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103, 104})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000"); err != nil {
		t.Fatalf("a replacement while the voter replaced before is gone for good: %v", err)
	}
	r.failover()
	h = &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	if err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000"); err != nil {
		t.Fatalf("after a failover: %v", err)
	}
}

// A failover forgets no removed voter awaiting its deletion: the voter on node 105, replaced and
// fenced, learned its removal, reported it and went silent; past two report intervals of a new
// leader, which never hears it, a second replacement is still refused and status still lists it.
// Once 105 is fenced, as starting it on an empty disk under its node ID does, the guard lifts.
func TestASilentRemovedVoterStillAwaitsItsDeletionAfterAFailover(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 5
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.ctl.fence([]uint32{103, 104})
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	r.ctl.VoterReport(1, 105, 0, []ReplicaReport{{Group: 1, ID: 5, ConfIndex: 7, Joint: true, Removed: true, Voters: []uint64{1, 2, 3}}})
	r.step(&ControlInputs{Now: 1})
	r.ctl.begin(1 + 3*chunkstore.NodeDownAfter)
	r.failover()
	r.ctl.begin(1 + 3*chunkstore.NodeDownAfter + 2*reportInterval)
	listed := 0
	r.ctl.EachRemovedVoter(func(node uint32, id uint64, _ core.Tick, _ bool) {
		if node == 105 && id == 5 {
			listed++
		}
	})
	h := &CtlHost{shard: r.c.n[r.l].s, ctl: r.ctl, group: 1}
	err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000")
	if err == nil || !strings.Contains(err.Error(), "awaits its deletion") || listed != 1 {
		t.Fatalf("after a failover, a replacement while node 105 awaits its deletion: %v; status lists it %d times", err, listed)
	}
	r.ctl.fence([]uint32{105})
	r.step(&ControlInputs{Now: r.ctl.now})
	if err := h.replaceVoter(103, Replica{ID: 6, Node: 106}, "10.0.0.6:7000"); err != nil {
		t.Fatalf("once node 105 is fenced: %v", err)
	}
}

// TestARemovedVoterSilentAcrossAFailoverIsNotListedAsHeardJustNow: node 105 reported its removal
// at tick 1 and was never heard again. After a failover, the new leader's status must not say it
// was heard at the failover: an operator reading "last heard 2s ago" looks for a running voter.
func TestARemovedVoterSilentAcrossAFailoverIsNotListedAsHeardJustNow(t *testing.T) {
	r := newCtlRun(t)
	m := twoGroups()
	m.Groups[0].Voters, m.Groups[0].LastID = []Replica{{ID: 1, Node: 101}, {ID: 2, Node: 102}, {ID: 3, Node: 103}}, 5
	if err := r.ctl.SetShardMap(m); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Disks: disks(0, 1, 2, 3, 4)})
	r.ctl.VoterReport(1, 105, 0, []ReplicaReport{{Group: 1, ID: 5, ConfIndex: 7, Joint: true, Removed: true, Voters: []uint64{1, 2, 3}}})
	r.step(&ControlInputs{Now: 1})
	failedOver := core.Tick(1 + 3*chunkstore.NodeDownAfter)
	r.ctl.begin(failedOver)
	r.failover()
	r.ctl.begin(failedOver + 2*reportInterval)
	r.ctl.EachRemovedVoter(func(node uint32, _ uint64, heard core.Tick, _ bool) {
		if node == 105 && heard >= failedOver {
			t.Fatalf("node 105, silent since tick 1, is listed heard at tick %d, after the failover at %d", heard, failedOver)
		}
	})
}

// TestARemovedVoterDownForGoodIsFencedOnAnEmptyDisk walks the operating fact the branch adds: a
// removed voter down for good holds the replacement guard across a failover until it is started
// again on an empty disk under its node ID, where it is refused and fenced, and the guard lifts.
func TestARemovedVoterDownForGoodIsFencedOnAnEmptyDisk(t *testing.T) {
	r, l, dropped, plan := dropFollower(t)
	node := voterNode(uint64(dropped) + 1).Node
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.hs[l].Control().awaitsDeletion(node) {
			break
		}
	}
	if !r.hs[l].Control().awaitsDeletion(node) || r.hs[dropped].del.durable {
		t.Fatalf("the removal never committed in ctl/voters before the deletion: durable %v", r.hs[dropped].del.durable)
	}
	r.down[dropped] = true
	r.down[l] = true
	r.run(30 * reportInterval)
	r.down[l] = false
	nl := -1
	for range 300 {
		r.run(StepInterval)
		for i, h := range r.hs {
			if i != l && i != dropped && h != nil && h.Control() != nil {
				nl = i
			}
		}
		if nl >= 0 {
			break
		}
	}
	if nl < 0 {
		t.Fatal("no new leader")
	}
	r.run(3 * reportInterval)
	if !r.hs[nl].Control().awaitsDeletion(node) {
		t.Fatal("the new leader forgot the silent removed voter")
	}
	restaged := func() bool {
		c := r.hs[nl].Control()
		c.voterRemoved(Replica{ID: uint64(dropped) + 1, Node: node})
		return len(c.stagedRemoved) > 0
	}
	if restaged() {
		t.Fatal("a report of a removal the record holds is staged again: a write of ctl/voters per report")
	}
	r.down[dropped] = false
	r.lose(dropped, 41)
	r.ask0(dropped)
	if _, err := r.asks[dropped].Done(); !errors.Is(err, ErrVoterFenced) {
		t.Fatalf("the removed voter on an empty disk: %v", err)
	}
	if !r.fenceCommits(nl, node) {
		t.Fatal("the removed voter on an empty disk was never fenced")
	}
	r.run(3 * reportInterval)
	if r.hs[nl].Control().awaitsDeletion(node) {
		t.Fatal("the fenced removed voter still awaits its deletion")
	}
	if restaged() {
		t.Fatal("a report of the fenced voter's removal is staged: a write of ctl/voters per report")
	}
	r.hs[nl].Control().EachRemovedVoter(func(n uint32, _ uint64, _ core.Tick, _ bool) {
		if n == node {
			t.Fatal("status still lists the fenced removed voter as removed")
		}
	})
}
