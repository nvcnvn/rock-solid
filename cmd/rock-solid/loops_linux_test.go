package main

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/disklog"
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

// A device's loop bounds the pool its writes hold, or reads find no buffer beside many; the node's own loop takes no chunk writes.
func TestADevicesLoopBoundsWhatWritesHoldOfItsPool(t *testing.T) {
	p := &storageNode{cfg: nodeConfig{Node: 2}}
	write := chunkstore.AppendUpdate(nil, &chunkstore.Update{Kind: chunkstore.KindWrite, ID: 1, Len: 1})
	if c := p.network(1, true, poolBytes); c.Share == nil || c.Share(write) != chunkstore.WriteShare(write, poolBytes) || c.Share(write) == 0 {
		t.Error("a device's loop takes in writes without bound")
	}
	if p.network(0, false, poolBytes).Share != nil {
		t.Error("the node's loop bounds writes it never takes")
	}
}
