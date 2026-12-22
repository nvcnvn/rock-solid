package looptest

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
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

// Session 1's mount is live, the device leads groups 10 and 12, and both owners wait on the session
// to re-register. A membership with no map changes neither group. A map then names 20 in place of
// 10, so the mount, which takes it too, answers 10's asks no more: two leases on, 10's owner has
// asked to evict no one, serves no Txn or Read and leaves the disk on its delete. Group 12, which
// the map still names and the mount never answers, leads, serves and asks.
func TestTheOwnerOfAGroupTheMapDropsEvictsNoSession(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	next := planOf(nodeMetaGroup+10, 1, 1)
	next.Voters[0].Disk = 2
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	nm.take(nm.placed())
	for _, g := range []uint64{nodeMetaGroup, kept} {
		if nm.sendTo(g, 1, 10); nm.answers[nm.next] != nil {
			t.Fatalf("group %d answered %v after a membership with no map", g, nm.answers[nm.next])
		}
	}
	nm.take(node.Output{Hands: []node.Hand{{Device: 7, Answers: nm.m.ask, Table: chunkstore.SessionTable{Version: 1, Acked: 1, Next: 2, Live: []uint64{1}, Nodes: []uint32{90}}}}})

	nm.take(nm.placed(planOf(kept, 1, 1), next))
	nm.ticking = true
	for i := range core.TimerID(2) {
		nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: node.MetaTimer + i})
	}
	for end := nm.s.Time() + 2*meta.SessionLease; nm.s.Time() < end; {
		if !nm.s.Step() {
			t.Fatal("the kept group's clock stopped")
		}
	}
	nm.ticking = false
	nm.settle()
	var f ops.Facts
	nm.m.d.Facts(nm.l.Context(), &f)
	asked := func(g uint64) bool {
		return slices.ContainsFunc(f.Evicted, func(e ops.EvictAsk) bool { return e.Group == g })
	}
	if asked(nodeMetaGroup) {
		t.Fatalf("the owner of a group the map dropped asked to evict a live session: %+v", f.Evicted)
	}
	if !asked(kept) {
		t.Fatal("the owner of the group the map names asked to evict no session that never re-registered")
	}
	for _, g := range []uint64{nodeMetaGroup, kept} {
		var want error
		if g == nodeMetaGroup {
			want = meta.NotLeader{Group: g}
		}
		if nm.sendTo(g, 1, 10); nm.answers[nm.next] != want {
			t.Fatalf("group %d answered a Txn %v, want %v", g, nm.answers[nm.next], want)
		}
	}
	nm.postRead(&meta.Read{Start: nm.keys[1], End: append(slices.Clone(nm.keys[1]), 0), Limit: 1})
	if len(nm.reads) != 1 || nm.reads[0].Err != (meta.NotLeader{Group: nodeMetaGroup}) {
		t.Fatalf("the dropped group answered a Read %+v", nm.reads)
	}

	o := nm.placed(planOf(kept, 1, 1), next)
	o.Deletes = []meta.ReplicaRef{{Group: nodeMetaGroup, ID: 1}, {Group: kept, ID: 1}}
	nm.take(o)
	for nm.m.d.Removing() != 0 {
		if !nm.s.Step() {
			t.Fatal("the dropped group's replica never left the manifest")
		}
	}
	if nm.m.d.Meta(nodeMetaGroup) != nil || len(nm.m.d.Unmapped()) != 0 || nm.m.d.Meta(kept) == nil {
		t.Fatalf("the delete left the dropped group's replica, or took the kept one's: closed %v", nm.m.d.Unmapped())
	}
}

// mapOf is a map of plans: a real one names the control-plane group first, one below the first
// data group it booted. No plans is no map.
func mapOf(plans []meta.Group) []meta.Group {
	if len(plans) == 0 {
		return nil
	}
	return append([]meta.Group{{ID: nodeMetaGroup - 1}}, plans...)
}
