package looptest

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A shard whose records' copy needs more than its disk owner's whole pool fails them rather than
// wait for room that can never free, with every batch behind it (issue #19); another shard's
// records, in its batch or the next, are written.
func TestABatchOverTheOwnersWholePoolFailsItsRecords(t *testing.T) {
	for _, bigFirst := range []bool{true, false} {
		overPool(t, bigFirst)
	}
}

func overPool(t *testing.T, bigFirst bool) {
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	node := s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {})
	d := sim.NewDiskWith(1<<30/core.BlockSize, sim.DiskSettings{Latency: sim.DefaultDiskLatency})
	prodPool, ownPool := sim.NewPool(4<<20, 0), sim.NewPool(1<<20, 0)
	kp, ko := NewKernel(s, node.ID()), NewKernel(s, node.ID())
	prod := loop.New(loop.Config{Node: node.ID(), ID: 0, Pool: prodPool}, kp, &proposer{}, diskDriver{})
	var drv diskDriver
	owner := loop.New(loop.Config{Node: node.ID(), ID: 1, Pool: ownPool}, ko, &proposer{}, &drv)
	log := formatLog(t, d, ownPool, roundLogConfig(0), 1)
	dr, err := NewDisk(ko, d, ownPool)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.AttachDisk(dr); err != nil {
		t.Fatal(err)
	}
	drv.r = dr
	Add(node, kp, prod)
	AddWithDisk(node, ko, owner, dr)
	lg := owner.AttachLog(log, roundLogConfig(0), 1, logIOs, 2)
	big := &stub{l: prod, pool: prodPool, size: 2 << 20}
	small := &stub{l: prod, pool: prodPool}
	big.id = prod.AddShard(big, lg)
	small.id = prod.AddShard(small, lg)
	if bigFirst {
		big.propose(0)
		small.propose(0)
	} else {
		small.propose(0)
		big.propose(0)
	}
	for s.Step() {
	}
	if !errors.Is(big.err, loop.ErrBatchOverPool) || big.flight != 0 {
		t.Fatalf("big first %v: the shard over the owner's pool: err %v, %d in flight", bigFirst, big.err, big.flight)
	}
	if small.err != nil || small.durable != 1 {
		t.Fatalf("big first %v: the other shard: err %v, %d durable", bigFirst, small.err, small.durable)
	}
	if prodPool.Live() != 0 {
		t.Fatalf("big first %v: the producer keeps %d buffers", bigFirst, prodPool.Live())
	}
}
