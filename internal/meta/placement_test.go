package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

const minute = core.Tick(60_000_000)

// cluster records two disks on each of n metadata nodes: node i's disks have IDs 2i+1 and 2i+2 and logs 10i+1 and 10i+2.
func cluster(t *testing.T, n int) (*chunkstore.DiskRecord, []uint32) {
	var r chunkstore.DiskRecord
	var nodes []uint32
	for i := range uint32(n) {
		nodes = append(nodes, i)
		for dev := range uint64(2) {
			if _, err := r.Report(i, dev, uint64(10*i+1)+dev, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	return &r, nodes
}

// downNode marks every disk of node down since since, as the failure detector does when the node stops.
func downNode(r *chunkstore.DiskRecord, node uint32, since core.Tick) {
	for _, d := range r.Disks() {
		if d.Node == node {
			r.Down(d.ID, since)
		}
	}
}

func voterNodes(g *Group) []uint32 {
	var ns []uint32
	for _, v := range g.Voters {
		ns = append(ns, v.Node)
	}
	return ns
}

func TestEachGroupGetsThreeVotersOnePerNodeOnTheLeastLoadedDisk(t *testing.T) {
	r, nodes := cluster(t, 3)
	m := ShardMap{Groups: []Group{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}}}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	load := map[uint32]int{}
	for _, g := range m.Groups {
		if !slices.Equal(voterNodes(&g), []uint32{0, 1, 2}) {
			t.Fatalf("group %d on nodes %v", g.ID, voterNodes(&g))
		}
		for k, v := range g.Voters {
			if v.ID != uint64(k)+1 {
				t.Fatalf("group %d voter %d has ID %d", g.ID, k, v.ID)
			}
			load[v.Disk]++
		}
	}
	for d := uint32(1); d <= 6; d++ {
		if load[d] != 2 {
			t.Fatalf("disk loads %v, want two voters on each of six disks", load)
		}
	}
}

func TestAVoterDownForRefillAfterIsReplacedOnAFourthNode(t *testing.T) {
	r, nodes := cluster(t, 4)
	m := ShardMap{Groups: []Group{{ID: 7}}}
	m = PlaceVoters(&m, nodes[:3], r.Disks(), nil, 0)
	before := m.Groups[0]
	downNode(r, 2, minute)
	m = PlaceVoters(&m, nodes, r.Disks(), nil, minute+chunkstore.RefillAfter-1)
	if !slices.Equal(m.Groups[0].Voters, before.Voters) {
		t.Fatalf("replaced a voter down 9 minutes 59 s: %+v", m.Groups[0].Voters)
	}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, minute+chunkstore.RefillAfter)
	g := m.Groups[0]
	want := Replica{ID: 4, Node: 3, Disk: 7}
	if !slices.Equal(g.Voters[:2], before.Voters[:2]) || g.Voters[2] != want || g.LastID != 4 {
		t.Fatalf("voters %+v, last ID %d: want C replaced by %+v", g.Voters, g.LastID, want)
	}
}

// A group's first fill sets its Boot to the voters it placed, one on a single metadata node, and
// no later fill changes it: the voters added later join with empty storage.
func TestAGroupsFirstFillSetsItsBootVoters(t *testing.T) {
	r, nodes := cluster(t, 3)
	m := ShardMap{Groups: []Group{{ID: 7}}}
	m = PlaceVoters(&m, nodes[:1], r.Disks(), nil, 0)
	if g := m.Groups[0]; g.Boot != 1 || g.LastID != 1 {
		t.Fatalf("a first fill on one node gave boot %d, last ID %d", g.Boot, g.LastID)
	}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	if g := m.Groups[0]; g.Boot != 1 || g.LastID != 3 || len(g.Voters) != 3 {
		t.Fatalf("a later fill gave boot %d, last ID %d and voters %+v", g.Boot, g.LastID, g.Voters)
	}
	m = PlaceVoters(&ShardMap{Groups: []Group{{ID: 8}}}, nodes, r.Disks(), nil, 0)
	if g := m.Groups[0]; g.Boot != 3 {
		t.Fatalf("a first fill on three nodes gave boot %d", g.Boot)
	}
}

func TestOnThreeNodesAVoterWhoseNodeIsDownStays(t *testing.T) {
	r, nodes := cluster(t, 3)
	m := ShardMap{Groups: []Group{{ID: 0}, {ID: 1}}}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	before := slices.Clone(m.Groups)
	downNode(r, 2, 0)
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 60*minute)
	for i, g := range m.Groups {
		if !slices.Equal(g.Voters, before[i].Voters) || g.LastID != before[i].LastID {
			t.Fatalf("group %d changed with only its own voters' nodes left: %+v", g.ID, g)
		}
	}
}

// A disk whose log is gone, a new log having been reported on its device, loses its voters at once,
// to another disk of the same node when no other node is free: the new disk, which holds none.
func TestAVoterWhoseLogIsGoneMovesAtOnceToAnotherDiskOfItsNode(t *testing.T) {
	r, nodes := cluster(t, 3)
	m := ShardMap{Groups: []Group{{ID: 0}, {ID: 1}, {ID: 2}}}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	var on []int
	for i, g := range m.Groups {
		if g.Voters[2].Disk == 5 {
			on = append(on, i)
		}
	}
	fresh, err := r.Report(2, 0, 99, "")
	if err != nil {
		t.Fatal(err)
	}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 1)
	if len(on) == 0 {
		t.Fatal("no group had a voter on disk 5")
	}
	for _, i := range on {
		v := m.Groups[i].Voters[2]
		if v.Node != 2 || v.Disk == 5 || v.ID != 4 {
			t.Fatalf("group %d's voter on the lost disk became %+v", m.Groups[i].ID, v)
		}
	}
	if v := m.Groups[on[0]].Voters[2]; v.Disk != fresh {
		t.Fatalf("the first voter moved to disk %d, not the empty new disk %d", v.Disk, fresh)
	}
}

// A replacement whose own disk fails before the swap is planned elsewhere the same way, under a
// new ID; the group's leader then removes the planned learner and adds the new one.
func TestAPlannedReplacementThatFailsIsReplacedAgain(t *testing.T) {
	r, nodes := cluster(t, 5)
	m := ShardMap{Groups: []Group{{ID: 0}}}
	m = PlaceVoters(&m, nodes[:3], r.Disks(), nil, 0)
	downNode(r, 2, 0)
	m = PlaceVoters(&m, nodes[:4], r.Disks(), nil, chunkstore.RefillAfter)
	if v := m.Groups[0].Voters[2]; v.Node != 3 || v.ID != 4 {
		t.Fatalf("first replacement %+v", v)
	}
	downNode(r, 3, chunkstore.RefillAfter)
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 2*chunkstore.RefillAfter)
	if v := m.Groups[0].Voters[2]; v.Node != 4 || v.ID != 5 {
		t.Fatalf("second replacement %+v", v)
	}
}

func TestADiskOffTheMetadataNodesTakesNoVoter(t *testing.T) {
	r, nodes := cluster(t, 4)
	m := ShardMap{Groups: []Group{{ID: 0}}}
	m = PlaceVoters(&m, nodes[1:], r.Disks(), nil, 0)
	if !slices.Equal(voterNodes(&m.Groups[0]), []uint32{1, 2, 3}) {
		t.Fatalf("voters on nodes %v", voterNodes(&m.Groups[0]))
	}
}

// A disk that went down and then reported its log from another node takes its voter there; the
// voter is placed again under a new ID, so no node ends up with two voters of the group.
func TestAVoterWhoseDiskMovedNodesIsPlacedAgain(t *testing.T) {
	r, nodes := cluster(t, 4)
	m := ShardMap{Groups: []Group{{ID: 0}}}
	m = PlaceVoters(&m, nodes[:3], r.Disks(), nil, 0)
	moved := m.Groups[0].Voters[0]
	r.Down(moved.Disk, 0)
	if _, err := r.Report(m.Groups[0].Voters[1].Node, r.Disks()[moved.Disk-1].Device, r.Disks()[moved.Disk-1].Log, ""); err != nil {
		t.Fatal(err)
	}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 1)
	g := m.Groups[0]
	if g.Voters[0].ID != 4 || g.LastID != 4 {
		t.Fatalf("voters %+v: want the moved voter placed again as replica 4", g.Voters)
	}
	seen := map[uint32]bool{}
	for _, v := range g.Voters {
		node := r.Disks()[v.Disk-1].Node
		if seen[node] {
			t.Fatalf("two voters on node %d: %+v", node, g.Voters)
		}
		seen[node] = true
	}
}

// A voter whose disk moved to a node holding no other voter of its group is placed again on
// another disk, even when the moved disk is the least loaded one there.
func TestAVoterWhoseDiskMovedIsNotPlacedAgainOnThatDisk(t *testing.T) {
	r, nodes := cluster(t, 4)
	m := ShardMap{}
	for id := range uint64(12) {
		m.Groups = append(m.Groups, Group{ID: id + 1})
	}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	r.Down(1, 0)
	if _, err := r.Report(3, r.Disks()[0].Device, r.Disks()[0].Log, ""); err != nil {
		t.Fatal(err)
	}
	next := PlaceVoters(&m, nodes, r.Disks(), nil, 1)
	for gi, g := range next.Groups {
		for i, v := range g.Voters {
			if was := m.Groups[gi].Voters[i]; v.ID != was.ID && v.Disk == was.Disk {
				t.Fatalf("group %d: voter %d replaced by %d on the same disk %d", g.ID, was.ID, v.ID, v.Disk)
			}
		}
	}
}

// A halted voter is replaced like one whose disk has been down since the halt, after
// refill_after, and on another node: its own node's release halts there as well.
func TestAHaltedVoterIsReplacedOnAnotherNodeAfterRefillAfter(t *testing.T) {
	r, nodes := cluster(t, 4)
	m := ShardMap{Groups: []Group{{ID: 7}}}
	m = PlaceVoters(&m, nodes[:3], r.Disks(), nil, 0)
	before := m.Groups[0]
	halts := []Halt{{Group: 7, ID: before.Voters[2].ID, Since: minute}}
	m = PlaceVoters(&m, nodes, r.Disks(), halts, minute+chunkstore.RefillAfter-1)
	if !slices.Equal(m.Groups[0].Voters, before.Voters) {
		t.Fatalf("replaced a voter halted 9 minutes 59 s: %+v", m.Groups[0].Voters)
	}
	m = PlaceVoters(&m, nodes, r.Disks(), halts, minute+chunkstore.RefillAfter)
	g := m.Groups[0]
	if !slices.Equal(g.Voters[:2], before.Voters[:2]) || g.Voters[2].Node != 3 || g.Voters[2].ID != 4 {
		t.Fatalf("voters %+v: want the halted voter replaced on node 3 as replica 4", g.Voters)
	}
}

// On three nodes a halted voter stays: its node's other disk would run the same release.
func TestOnThreeNodesAHaltedVoterStays(t *testing.T) {
	r, nodes := cluster(t, 3)
	m := ShardMap{Groups: []Group{{ID: 7}}}
	m = PlaceVoters(&m, nodes, r.Disks(), nil, 0)
	before := m.Groups[0]
	m = PlaceVoters(&m, nodes, r.Disks(), []Halt{{Group: 7, ID: before.Voters[2].ID}}, 60*minute)
	if !slices.Equal(m.Groups[0].Voters, before.Voters) {
		t.Fatalf("voters %+v, want %+v", m.Groups[0].Voters, before.Voters)
	}
}

// A voter halted on a lost log, in a group at its boot plan whose voters all report holding it,
// the halted one among them, is replaced on another node once its node has reported the halt for
// refill_after: the report of holding the plan does not keep it.
func TestAVoterHaltedOnALostLogIsReplaced(t *testing.T) {
	r, in := poolRun(t)
	r.run(chunkstore.RefillAfter)
	v := r.ctl.ShardMap().Groups[1].Voters[2]
	r.reportReplicas(func(g *Group, w Replica) *ReplicaReport {
		return &ReplicaReport{Group: g.ID, ID: w.ID, ConfIndex: 1, Voters: planIDs(g)}
	})
	halt := func(age core.Tick) {
		nr := r.reports[v.Node]
		nr.Meta, nr.Halts = true, []HaltReport{{Group: 2, ID: v.ID, Index: 2, Cause: HaltLostLog, Age: age}}
		r.heartbeat(&nr)
		r.settle(in)
	}
	halt(chunkstore.RefillAfter - sec)
	if g := r.ctl.ShardMap().Groups[1]; g.Voters[2] != v {
		t.Fatalf("a voter halted short of refill_after was replaced: %+v", g.Voters)
	}
	r.run(sec)
	halt(chunkstore.RefillAfter)
	if g := r.ctl.ShardMap().Groups[1]; slices.Contains(g.Voters, v) || slices.Contains(voterNodes(&g), v.Node) {
		t.Fatalf("a voter halted on a lost log for refill_after stays: %+v", g.Voters)
	}
}
