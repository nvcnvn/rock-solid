package main

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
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
