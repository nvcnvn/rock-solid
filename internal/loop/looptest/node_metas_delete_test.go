package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
)

// A delete removes the replica it names, here one no leader reached, and one naming a replica the
// device never hosted, or another replica of a group it hosts, removes nothing. A delete wins over
// a plan: one taken with it, or a stale one after the removal is done, never hosts the deleted
// replica again.
func TestADeleteRemovesItsReplicaForGood(t *testing.T) {
	nm := newNodeMetas(t)
	joiner := uint64(nodeMetaGroup + 1)
	plans := []meta.Group{planOf(nodeMetaGroup, 1, 1), planOf(joiner, 1, 2)}
	nm.take(nm.placed(plans...))
	nm.lead()
	nm.send(4, 100)
	nm.take(node.Output{Deletes: []meta.ReplicaRef{{Group: joiner + 5, ID: 2}, {Group: joiner, ID: 3}}})
	if nm.m.d.Meta(joiner) == nil || nm.m.d.Removing() != 0 {
		t.Fatal("a delete of a replica the device does not host removed one")
	}
	o := nm.placed(plans...)
	o.Deletes = []meta.ReplicaRef{{Group: joiner, ID: 2}}
	nm.take(o)
	if nm.m.d.Meta(joiner) != nil {
		t.Fatal("the deleted replica is hosted")
	}
	for nm.m.d.Removing() != 0 {
		if !nm.s.Step() {
			t.Fatal("the removal never ended")
		}
	}
	nm.take(nm.placed(plans...))
	if nm.m.d.Meta(joiner) != nil {
		t.Fatal("a stale plan hosted the deleted replica again")
	}
	if !nm.goneNow(joiner, 2) {
		t.Fatal("the device never answered Gone for the replica it deleted")
	}
	nm.take(nm.placed(planOf(joiner, 1, 3)))
	if a := nm.m.d.Meta(joiner); a == nil || a.ReplicaID() != 3 {
		t.Fatalf("a plan placing a new replica of the group hosted %v", a)
	}
}

// A replica a plan placed and the map dropped before its leader reached it holds only its boot
// state and never learns its removal, so the control plane names it unreached: a delete removes it
// and it leaves the manifest, as does one of a Boot voter, which reports its boot configuration,
// before its group's first election. The same delete naming a leading replica that never learned
// its removal leaves that one running, as the leader's delete went on a report a peer's reaching it
// since makes stale.
func TestAReplicaOfAGroupDroppedBeforeItsLeaderReachedItIsFreed(t *testing.T) {
	nm := newNodeMetas(t)
	dropped, booted := uint64(nodeMetaGroup+1), uint64(nodeMetaGroup+2)
	boot := meta.Group{ID: booted, LastID: 3, Boot: 3, Voters: []meta.Replica{{ID: 1, Disk: 2}, {ID: 2, Disk: 1}, {ID: 3, Disk: 3}}}
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(dropped, 1, 2), boot))
	if b := nm.m.d.Meta(booted); b == nil || b.Shard() == nil || len(b.Shard().Report(nil).Voters) != 3 {
		t.Fatal("the Boot voter does not report its boot configuration")
	}
	nm.lead()
	nm.send(4, 100)
	if term := nm.m.d.Meta(booted).Shard().Raft().Term(); term != 0 {
		t.Fatalf("the Boot voter with no peer reached term %d", term)
	}
	nm.take(node.Output{Deletes: []meta.ReplicaRef{{Group: nodeMetaGroup, ID: 1}, {Group: dropped, ID: 2}, {Group: booted, ID: 2}}})
	if nm.m.d.Meta(dropped) != nil || nm.m.d.Meta(booted) != nil {
		t.Fatal("an unreached replica is hosted after its delete")
	}
	for nm.m.d.Removing() != 0 {
		if !nm.s.Step() {
			t.Fatal("the unreached replica never left the manifest")
		}
	}
	if a := nm.m.d.Meta(nodeMetaGroup); a == nil || a.Shard() == nil || a.Shard().Raft().Leader() != 1 {
		t.Fatal("a delete removed a leading replica that never learned its removal")
	}
	nm.send(4, 100)
	nm.check()
}

// A delete removes a replica a peer reached once it learned its removal: the plan drops a follower
// of the trio, not the highest ID, which would show the plan stale, the leader takes it out of the
// configuration, and the delete its device takes then removes it.
func TestADeleteRemovesAReachedReplicaThatLearnedItsRemoval(t *testing.T) {
	tr := newMetaTrio(t)
	f := 0
	if tr.leader() == 0 {
		f = 1
	}
	g := meta.Group{ID: trioGroup, LastID: 3, Boot: 3}
	for i := range 3 {
		if i != f {
			g.Voters = append(g.Voters, meta.Replica{ID: uint64(i) + 1, Disk: uint32(i) + 1})
		}
	}
	for _, m := range tr.ds {
		m.taking.Plans = []meta.Group{g}
	}
	tr.until(func() bool {
		s := tr.shard(f)
		removed, _ := s.Raft().Removed()
		return s.Raft().Term() > 0 && removed
	})
	tr.ds[f].taking.Deletes = []meta.ReplicaRef{{Group: trioGroup, ID: uint64(f) + 1}}
	tr.until(func() bool { return tr.ds[f].d.Meta(trioGroup) == nil })
}

// A restart keeps a replica of a group the map dropped closed, whatever its term, taking no Txn,
// vote or purge (TestARestartKeepsAReplicaOfAGroupTheMapDroppedClosed), until a delete names it:
// the delete removes it, it leaves the manifest, and the next restart restores it no more, so its
// blobs are dead.
func TestADeleteRemovesAClosedReplicaOfADroppedGroup(t *testing.T) {
	nm := newNodeMetas(t)
	cfg := nm.replica()
	if err := nm.m.d.AddMeta(cfg); err != nil {
		t.Fatal(err)
	}
	nm.lead()
	nm.send(20, 100)
	nm.sd.Restart()
	nm.start(nil)
	if a := nm.m.d.Meta(nodeMetaGroup); a == nil || a.Shard() == nil || a.Shard().Raft().Term() == 0 {
		t.Fatal("the restart did not restore the replica that led")
	}
	nm.take(node.Output{Deletes: []meta.ReplicaRef{{Group: nodeMetaGroup, ID: 1}}})
	if nm.m.d.Meta(nodeMetaGroup) != nil || len(nm.m.d.Unmapped()) != 0 {
		t.Fatalf("the closed replica is hosted after its delete: unmapped %v", nm.m.d.Unmapped())
	}
	for nm.m.d.Removing() != 0 {
		if !nm.s.Step() {
			t.Fatal("the closed replica never left the manifest")
		}
	}
	nm.sd.Restart()
	nm.start([]meta.RoundConfig{cfg})
	if nm.m.d.Meta(nodeMetaGroup) != nil {
		t.Fatal("a restart restored the deleted replica")
	}
}
