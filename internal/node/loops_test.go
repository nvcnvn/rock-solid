package node

import (
	"errors"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device's loop keeps what the node hands it before its first membership, the voter the node
// last moved to and the newest placement table and delta, and its Device starts with them.
func TestADeviceStartsWithWhatTheNodeHandedItBefore(t *testing.T) {
	ctx := core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(16<<20, 0)}
	dl := DeviceLoop{Cfg: DeviceConfig{Device: 7, Blocks: devBlocks, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl}}
	at := core.NodeID{Node: 9}
	for _, o := range []Output{{Moved: true, Ctl: at}, {Table: &chunkstore.Table{Epoch: 4}}, {Table: &chunkstore.Table{Epoch: 3}}, {Delta: &chunkstore.Delta{Epoch: 5}}} {
		if dl.Take(&ctx, &o) {
			t.Fatalf("%+v started the device before a membership", o)
		}
	}
	if !dl.Take(&ctx, &Output{Member: true}) {
		t.Fatal("the first membership did not start the device")
	}
	if d := dl.D; d.auth != at || d.table.Epoch != 4 || d.dropped != 5 {
		t.Fatalf("the device started reporting to %+v on epoch %d, a delta of epoch %d dropped", d.auth, d.table.Epoch, d.dropped)
	}
}

// The restart wait counts from the loop's start, not from the first membership, which a control plane that restarted with
// the node sends only after its own: the two waits run beside each other. A loop never begun waits from the membership.
func TestTheRestartWaitCountsFromTheLoopsStart(t *testing.T) {
	const start = 100 * Interval
	for _, begun := range []bool{true, false} {
		pool := sim.NewPool(16<<20, 0)
		at := func(d core.Tick) *core.Context { return &core.Context{Now: start + d, Raw: start + d, Pool: pool} }
		dl := DeviceLoop{Cfg: DeviceConfig{Device: 7, Blocks: devBlocks, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl}}
		if begun {
			dl.Begin(at(0))
			dl.Begin(at(Interval))
		}
		took := at(3 * Interval)
		dl.Take(took, &Output{Member: true})
		want := start + lease.DefaultConfig.Lease
		if !begun {
			want += 3 * Interval
		}
		if end := dl.Cfg.Meta.Shard.Raft.Grantor.WaitEnd(lease.Now(took)); end != want {
			t.Errorf("begun %v: the wait ends %d µs after the start, want %d", begun, end-start, want-start)
		}
	}
}

// The restart wait counts from Begin, so a loop does not begin before the daemon claimed its device, or failed to.
func TestADevicesLoopDoesNotBeginBeforeItsDeviceIsClaimed(t *testing.T) {
	for _, c := range []struct {
		cfg    DeviceConfig
		panics bool
	}{{DeviceConfig{}, true}, {DeviceConfig{Blocks: devBlocks}, false}, {DeviceConfig{Err: errors.New("busy")}, false}} {
		func() {
			defer func() {
				if r := recover(); (r != nil) != c.panics {
					t.Errorf("Begin with %d blocks and error %v: panic %v", c.cfg.Blocks, c.cfg.Err, r)
				}
			}()
			dl := DeviceLoop{Cfg: c.cfg}
			dl.Begin(&core.Context{Now: 1, Raw: 1})
		}()
	}
}

// A device's loop answers a Txn or Read that comes before its Device starts NotLeader naming no
// leader, as a server with no replica of the group does: the router has no timeout, so one left
// unanswered would wait as long as the connection lasts.
func TestADeviceLoopAnswersWhatComesBeforeItsDeviceStarts(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	ctx := core.Context{Now: 1, Raw: 1, Pool: pool}
	var dl DeviceLoop
	peer := core.NodeID{Node: 4}
	txn, rd := core.Event{Kind: core.EvNetRecv, Peer: peer}, core.Event{Kind: core.EvNetRecv, Peer: peer}
	if err := meta.EncodeTxn(pool, 20, 3, &meta.Txn{Ops: []meta.Op{meta.Put([]byte("k"), []byte("v"))}}, &txn.Msg); err != nil {
		t.Fatal(err)
	}
	if err := meta.EncodeRead(pool, 20, 4, &meta.Read{Start: []byte("k"), Limit: 1}, &rd.Msg); err != nil {
		t.Fatal(err)
	}
	dl.OnEvent(&ctx, &txn)
	dl.OnEvent(&ctx, &rd)
	var a meta.Answer
	var ra meta.ReadAnswer
	want := meta.NotLeader{Group: 20}
	if acts := dl.Out.Actions; len(acts) != 2 || acts[0].Peer != peer || acts[1].Peer != peer ||
		meta.DecodeAnswer(pool, &acts[0].Msg, &a) != nil || a.Token != 3 || a.Err != want ||
		meta.DecodeReadAnswer(pool, &acts[1].Msg, &ra) != nil || ra.Token != 4 || ra.Err != want {
		t.Fatalf("answered %+v: %+v, %+v", acts, a, ra)
	}
}

// The facts of a restored group's replica say the group waits for its load, as status reads them;
// those of a group no restore made do not.
func TestAReplicasFactsSayItsGroupIsBeingRestored(t *testing.T) {
	for _, restored := range []bool{false, true} {
		st := raftshard.NewStorage()
		if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1}}}}); err != nil {
			t.Fatal(err)
		}
		cfg := meta.Config{Tree: lsm.Config{MaxPiece: 64 << 10}, Restored: restored}
		cfg.Raft = raftshard.Config{ID: 1, Group: 21, Storage: st, Seed: 1}
		sh, err := meta.NewShard(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx := core.Context{Now: 7_000_000, Raw: 7_000_000}
		if r := replicaFacts(&ctx, sh, 0, nil, nil)[0]; r.Restoring != restored || (r.RestoreIdleUs != 0) != restored {
			t.Errorf("a replica restored %v reports %+v", restored, r)
		}
		sh.Close()
	}
}

// A device starts the replicas of data groups a metadata restore made as such, by the shard map it
// starts with, so a restart in the middle of the load finds them closed; no other group's.
func TestADeviceStartsARestoredGroupsReplicaAsOne(t *testing.T) {
	for restores := range uint64(3) {
		ctx := core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(16<<20, 0)}
		dl := DeviceLoop{Cfg: DeviceConfig{Device: 7, Blocks: devBlocks, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl}}
		plans := []meta.Group{{ID: group}, {ID: group + 1 + restores, Start: []byte{meta.SpaceVolume}}}
		if !dl.Take(&ctx, &Output{Member: true, Plans: plans}) || len(dl.Cfg.Metas) != 1 {
			t.Fatalf("the device started with %d data groups' settings", len(dl.Cfg.Metas))
		}
		if at, later := dl.Cfg.Metas[0].Shard.Restored, dl.D.cfg.metaOf(plans).Shard.Restored; at != (restores > 0) || later != at {
			t.Errorf("after %d restores the group's replica starts as a restore's: %v, one hosted later: %v", restores, at, later)
		}
	}
}
