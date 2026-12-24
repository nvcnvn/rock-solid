package main

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A loop's pool holds the most recovery takes of a disk's store log, at any size the disk scales
// it to, and of a voter's log: a smaller pool would fail every restart's recovery.
func TestALoopsPoolHoldsEveryLogsRecovery(t *testing.T) {
	for _, c := range []struct {
		name string
		log  disklog.Config
	}{{"store", storeConfig().Log}, {"store on 16 TiB", storeConfig().Log.ScaledTo(16 << 40)}, {"store on 256 MiB", storeConfig().Log.ScaledTo(256 << 20)},
		{"voter", ctlLog(disklog.DefaultConfig().MaxReplayBytes)}} {
		if need := disklog.RecoveryBytes(c.log); need > poolBytes {
			t.Errorf("%s: recovery takes %d bytes, a loop's pool holds %d", c.name, need, poolBytes)
		}
	}
}

// A device's restart wait counts from its loop's first event, whatever that is, and not from the first membership.
func TestADevicesRestartWaitCountsFromItsLoopsFirstEvent(t *testing.T) {
	const start, second = 100_000_000, 1_000_000
	pool := sim.NewPool(16<<20, 0)
	m := &deviceMachine{p: &storageNode{loops: []*nodeLoop{{}, {}}},
		dl: node.DeviceLoop{Cfg: node.DeviceConfig{Device: 7, Loop: 1, Blocks: 1 << 14, Store: storetest.Config(), Seed: 1, Group: ctlGroup}}}
	m.OnEvent(&core.Context{Now: start, Raw: start, Pool: pool}, &core.Event{Kind: core.EvTimer}, nil)
	member := &core.Context{Now: start + 3*second, Raw: start + 3*second, Pool: pool}
	m.take(member, &node.Output{Member: true})
	if end, want := m.dl.Cfg.Meta.Shard.Raft.Grantor.WaitEnd(lease.Now(member)), start+lease.DefaultConfig.Lease; end != want {
		t.Errorf("the wait ends %d µs after the loop's first event, want %d", end-start, want-start)
	}
}

// A device's loop keeps some of its pool from clients' writes, or reads find no buffer beside many, and less from members' copies, with room between
// for the longest one, or loops full of writes wait for each other for good. The node's own loop takes no writes in.
func TestADevicesLoopKeepsRoomFromWrites(t *testing.T) {
	p := &storageNode{cfg: nodeConfig{Node: 2}}
	pool, err := loop.NewPool(poolBytes, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if p.network(0, pool, false).Use != nil {
		t.Error("the node's loop tells writes apart")
	}
	use := p.network(1, pool, true).Use
	left := func(kind chunkstore.Kind) int {
		u := use(chunkstore.AppendUpdate(nil, &chunkstore.Update{Kind: kind, ID: 1, Len: 1}))
		for err := error(nil); err == nil; {
			_, err = pool.AllocFor(core.BlockSize, u)
		}
		return pool.Available()
	}
	writes, copies := left(chunkstore.KindWrite), left(chunkstore.KindReplicaWrite)
	if copies < core.ChunkSize || writes-copies < core.ChunkSize {
		t.Errorf("clients' writes leave %d bytes free and members' copies %d, a chunk being %d", writes, copies, core.ChunkSize)
	}
}
