package looptest

import (
	"errors"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A replica whose removal the store has yet to take, when a map drops its group, is not kept
// closed: it is gone already, however many memberships come before the store takes the removal.
func TestAMapThatDropsAGroupBeingRemovedKeepsNothingClosed(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	nm.send(4, 100)
	// The removal's reply is held back, as one behind a disk round is.
	nm.holdRemoved = true
	nm.removeNow(nodeMetaGroup, nil)
	for range 3 {
		nm.take(nm.placed(planOf(kept, 1, 1)))
		if u := nm.m.d.Unmapped(); len(u) != 0 {
			t.Fatalf("a replica the device removed is kept closed: %v", u)
		}
	}
	nm.holdRemoved = false
	for _, r := range nm.heldRemoved {
		nm.m.d.OnReply(r)
	}
	nm.sendTo(kept, 1, 10)
	if err := nm.answers[nm.next]; err != nil {
		t.Fatalf("the kept group answered %v", err)
	}
}

// Txns a closed leader of three voters holds, its peers cut from it by their own closing, are all
// answered once its delete arrives, and none as applied that is not.
func TestAClosedLeaderAnswersEveryTxnItHoldsByItsDelete(t *testing.T) {
	tr := newMetaTrio(t)
	l := tr.leader()
	tr.run(10_000_000)
	other := []meta.Group{{ID: trioGroup + 1, LastID: 1, Boot: 1, Voters: []meta.Replica{{ID: 1, Disk: 9}}}}
	for i, m := range tr.ds {
		if i != l {
			m.taking.Plans = other
		}
	}
	tr.take()
	for tok := uint64(1); tok <= 5; tok++ {
		tr.post(l, func(pool core.BufPool, msg *core.Msg) error {
			return meta.EncodeTxn(pool, trioGroup, tok, &meta.Txn{Ops: []meta.Op{meta.Put([]byte{1, byte(tok)}, []byte("v"))}}, msg)
		})
	}
	tr.run(1000)
	tr.ds[l].taking.Plans = other
	tr.take()
	tr.run(5_000_000)
	t.Logf("answered before the delete: %v", tr.answers)
	for i, m := range tr.ds {
		m.taking.Deletes = []meta.ReplicaRef{{Group: trioGroup, ID: uint64(i) + 1}}
	}
	tr.take()
	tr.run(5_000_000)
	for tok := uint64(1); tok <= 5; tok++ {
		if err, ok := tr.answers[tok]; !ok || !errors.Is(err, raft.ErrProposalDropped) {
			t.Fatalf("Txn %d answered %v, %v", tok, err, ok)
		}
	}
	for i := range tr.ds {
		if tr.ds[i].d.Meta(trioGroup) != nil || tr.ds[i].d.Removing() != 0 {
			t.Fatalf("device %d still holds the replica", i)
		}
	}
}

// A map that drops a group in the same pass that a plan hosted its replica, before the replica's
// boot round is durable: the replica still starts, is reported and leaves on its delete.
func TestAReplicaDroppedBeforeItStartsLeavesOnItsDelete(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(kept, 1, 1)))
	nm.lead(kept)
	nm.taking = nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1))
	nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: nodeMetaTake})
	for nm.m.d.Meta(nodeMetaGroup) == nil {
		if !nm.s.Step() {
			t.Fatal("never hosted")
		}
	}
	if nm.m.d.Meta(nodeMetaGroup).Shard() != nil {
		t.Fatal("started already")
	}
	nm.take(nm.placed(planOf(kept, 1, 1)))
	nm.take(nm.placed(planOf(kept, 1, 1)))
	found := false
	for _, r := range nm.reported {
		found = found || r.Group == nodeMetaGroup
	}
	if !found {
		t.Fatal("the closed replica is not reported, so never deleted")
	}
	nm.take(node.Output{Deletes: []meta.ReplicaRef{{Group: nodeMetaGroup, ID: 1}}})
	if nm.m.d.Meta(nodeMetaGroup) != nil {
		t.Fatal("still hosted")
	}
}

// A process that stops between the close and the delete restores the replica closed; the delete
// then removes it and the disk forgets it.
func TestARestartBetweenTheCloseAndTheDeleteKeepsItClosed(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	nm.send(20, 900)
	nm.sendTo(kept, 5, 100)
	nm.take(nm.placed(planOf(kept, 1, 1)))
	nm.sd.Restart()
	nm.start([]meta.RoundConfig{nm.replicaOf(kept)})
	if u := nm.m.d.Unmapped(); len(u) != 1 || u[0].Group != nodeMetaGroup {
		t.Fatalf("closed after the restart: %v", u)
	}
	for range 3 {
		nm.take(nm.placed(planOf(kept, 1, 1)))
	}
	if u := nm.m.d.Unmapped(); len(u) != 1 {
		t.Fatalf("closed after three memberships: %v", u)
	}
	nm.take(node.Output{Deletes: []meta.ReplicaRef{{Group: nodeMetaGroup, ID: 1}}})
	for nm.m.d.Removing() != 0 {
		if !nm.s.Step() {
			t.Fatal("never left the manifest")
		}
	}
	nm.sd.Restart()
	nm.start([]meta.RoundConfig{nm.replicaOf(kept)})
	if nm.m.d.Meta(nodeMetaGroup) != nil || len(nm.m.d.Unmapped()) != 0 {
		t.Fatal("restored after its delete")
	}
	if nm.m.d.Meta(kept) == nil {
		t.Fatal("the kept group's replica is lost")
	}
}

// A device that recovers under the settings of a map naming the group closes the restored replica
// at the first membership whose map drops it, taken before or after its replay ends.
func TestAMapTakenDuringRecoveryClosesTheDroppedReplica(t *testing.T) {
	for _, steps := range []int{1, 2, 3, 5, 8, 12, 20, 40} {
		nm := newNodeMetas(t)
		kept := uint64(nodeMetaGroup + 2)
		nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
		nm.lead(nodeMetaGroup, kept)
		nm.send(40, 900)
		nm.sendTo(kept, 4, 100)
		o := nm.placed(planOf(kept, 1, 1))
		nm.sd.Restart()
		nm.boot([]meta.RoundConfig{nm.replicaOf(nodeMetaGroup), nm.replicaOf(kept)})
		for nm.m.d == nil {
			nm.s.Step()
		}
		for range steps {
			nm.s.Step()
		}
		nm.take(o)
		nm.take(o) // the next heartbeat's answer
		if u := nm.m.d.Unmapped(); len(u) != 1 || u[0].Group != nodeMetaGroup {
			t.Fatalf("after %d steps: closed %v", steps, u)
		}
		nm.sendTo(nodeMetaGroup, 1, 10)
		if err := nm.answers[nm.next]; err != (meta.NotLeader{Group: nodeMetaGroup}) {
			t.Fatalf("after %d steps the closed replica answered %v", steps, err)
		}
	}
}

// A closed leader answers an export NotLeader: a backup taken after a restore replaced the group is
// never of the replaced state.
func TestAClosedLeaderRefusesAnExport(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	nm.send(1, 10)
	nm.take(nm.placed(planOf(kept, 1, 1)))
	for _, g := range []uint64{kept, nodeMetaGroup} {
		ev := core.Event{Kind: core.EvNetRecv, Peer: nodeMetaPeer}
		if err := meta.EncodeExportRead(nm.l.Context().Pool, g, 500+g, &meta.ExportRead{View: g}, &ev.Msg); err != nil {
			t.Fatal(err)
		}
		nm.l.Inbox().Post(&ev)
		nm.settle()
	}
	if len(nm.exports) != 2 || nm.exports[0].Err != nil || nm.exports[1].Err != (meta.NotLeader{Group: nodeMetaGroup}) {
		t.Fatalf("the exports answered %+v", nm.exports)
	}
}

// A session table handed to a device whose replica closed while it led asks for no eviction and
// frees nothing on it.
func TestASessionTableAfterTheCloseMakesTheClosedLeaderAskNothing(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	hand := func(v uint64) node.Output {
		return node.Output{Hands: []node.Hand{{Device: 7, Answers: nm.m.ask, Table: chunkstore.SessionTable{Version: v, Acked: v, Next: 2, Live: []uint64{1}, Nodes: []uint32{90}}}}}
	}
	nm.take(hand(1))
	nm.take(nm.placed(planOf(kept, 1, 1)))
	nm.ticking = true
	nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: node.MetaTimer + 1})
	for v, end := uint64(2), nm.s.Time()+3*meta.SessionLease; nm.s.Time() < end; v++ {
		nm.taking = hand(v)
		nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: nodeMetaTake})
		for next := nm.s.Time() + 1_000_000; nm.s.Time() < next; {
			if !nm.s.Step() {
				t.Fatal("the clock stopped")
			}
		}
	}
	nm.ticking = false
	nm.settle()
	var f ops.Facts
	nm.m.d.Facts(nm.l.Context(), &f)
	n := 0
	for _, e := range f.Evicted {
		if e.Group == nodeMetaGroup {
			t.Fatalf("the closed owner asked to evict: %+v", f.Evicted)
		}
		n++
	}
	if n == 0 {
		t.Fatal("the kept owner asked nothing: the test watches nothing")
	}
}

// A punch in flight when a map drops its purger's group is sent no more: the node's own map says a
// restored export may name its chunk again.
func TestTheCloseEndsAPunchInFlight(t *testing.T) {
	primary := core.NodeID{Node: 55, Loop: 1}
	for _, dropped := range []bool{false, true} {
		nm := newNodeMetas(t)
		nm.watch = primary
		if err := nm.m.d.AddMeta(nm.replica()); err != nil {
			t.Fatal(err)
		}
		nm.lead()
		fs := &meta.FS{Volume: 1}
		if err := fs.CreateVolume(&meta.Volume{Pool: 1}, nil, 0, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2}); err != nil {
			t.Fatal(err)
		}
		nm.postTxn(1, &fs.Txn)
		a := orphanAttr
		a.Size = 1 << 20
		if err := fs.Create(meta.RootInode, meta.RootInode, fileName(5), 5, &a, nil, 1); err != nil {
			t.Fatal(err)
		}
		nm.postTxn(2, &fs.Txn)
		nm.take(node.Output{Hands: []node.Hand{{Device: 7, Answers: nm.m.ask, Table: chunkstore.SessionTable{Version: 1, Acked: 1, Next: 1}}}})
		if err := fs.Unlink(meta.RootInode, fileName(5), 5, &a, 2); err != nil {
			t.Fatal(err)
		}
		nm.postTxn(3, &fs.Txn)
		for tok := uint64(1); tok <= 3; tok++ {
			if err, ok := nm.answers[tok]; !ok || err != nil {
				t.Fatalf("Txn %d answered %v, %v", tok, ok, err)
			}
		}
		run := func(o node.Output, d core.Tick) {
			nm.taking = o
			nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: nodeMetaTake})
			for end := nm.s.Time() + d; nm.s.Time() < end && nm.s.Step(); {
			}
		}
		pg := chunkstore.PGEntry{Interval: 1, Activated: 1, Members: []chunkstore.Member{{Disk: 9}}}
		o := nm.placed(planOf(nodeMetaGroup, 1, 1))
		o.Disks = append(o.Disks, meta.DiskAddr{Disk: 9, Log: 99, At: primary})
		run(o, 10_000)
		nm.ticking = true
		nm.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: node.MetaTimer})
		run(node.Output{Table: &chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1, PGs: []chunkstore.PGEntry{pg}}}}}, 3_000_000)
		if nm.watched == 0 {
			t.Fatal("the purger sent no punch")
		}
		if dropped {
			o.Plans = []meta.Group{planOf(nodeMetaGroup+2, 1, 1)}
		}
		run(o, 10_000)
		before := nm.watched
		run(o, 20_000_000)
		t.Logf("dropped %v: %d sends before, %d after", dropped, before, nm.watched-before)
		if resent := nm.watched > before; resent == dropped {
			t.Fatalf("dropped %v: %d more punches sent", dropped, nm.watched-before)
		}
	}
}

// A closed leader's facts name it closed, with no leader and no lease.
func TestAClosedReplicasFactsNameNoLeader(t *testing.T) {
	nm := newNodeMetas(t)
	kept := uint64(nodeMetaGroup + 2)
	nm.take(nm.placed(planOf(nodeMetaGroup, 1, 1), planOf(kept, 1, 1)))
	nm.lead(nodeMetaGroup, kept)
	nm.take(nm.placed(planOf(kept, 1, 1)))
	var f ops.Facts
	nm.m.d.Facts(nm.l.Context(), &f)
	if len(f.Replicas) != 2 {
		t.Fatalf("the facts of two replicas: %+v", f.Replicas)
	}
	for _, r := range f.Replicas {
		shut := r.Group == nodeMetaGroup
		if r.Closed != shut || r.Lease == shut || (r.Leader == 0) != shut || (r.Purge == nil) != shut {
			t.Fatalf("the facts of group %d's replica, closed %v: %+v", r.Group, shut, r)
		}
	}
}
