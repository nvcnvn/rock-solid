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

// A batch that waits for room in its disk owner's pool shows there as the loop's pool wait, its
// producer, copy's bytes and age, until the owner takes it: in #19 and #32 a disk's writes
// stopped behind such a batch and only the trace's PoolWait record said why.
func TestABatchWaitingForItsOwnersPoolShowsAsItsPoolWait(t *testing.T) {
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
	var taken []core.IOBuf
	for {
		b, err := ownPool.Alloc(core.BlockSize)
		if err != nil {
			break
		}
		taken = append(taken, b)
	}
	sh := &stub{l: prod, pool: prodPool, size: 64 << 10}
	sh.id = prod.AddShard(sh, lg)
	sh.propose(0)
	for s.Step() {
	}
	now := node.Context().Now + 1_000_000
	if w, ok := owner.PoolWait(now); !ok || w.From != 0 || w.Bytes != 64<<10 || w.Age < 1_000_000 {
		t.Fatalf("with the owner's pool full its pool wait is %+v, %v", w, ok)
	}
	for _, b := range taken {
		ownPool.Free(b)
	}
	ko.Wake()
	for s.Step() {
	}
	if w, ok := owner.PoolWait(node.Context().Now); ok || sh.durable == 0 {
		t.Fatalf("once the pool has room the owner's pool wait is %+v, and %d batches are durable", w, sh.durable)
	}
}

// TestRoundFullOwnerPoolDelaysBatches leaves the owner's pool room for two producer batches'
// copies: the batches that find it full wait for rounds to free it, which shows in the latency
// and in the owner's trace, none fails, and every proposal becomes durable.
func TestRoundFullOwnerPoolDelaysBatches(t *testing.T) {
	const n = 8
	free := newRoundRig(t, 1, n, 16, 1000, 20, 0)
	free.run(t)
	p50, _, _ := checkRounds(t, free, n)
	r := newRoundRig(t, 1, n, 16, 1000, 20, 0)
	pool := r.pools[n].(*sim.Pool)
	if _, err := pool.Alloc(pool.Available() - 32*core.BlockSize); err != nil {
		t.Fatal(err)
	}
	r.run(t)
	if full, _, _ := checkRounds(t, r, n); full < 3*p50/2 {
		t.Fatalf("p50 %d µs with the owner's pool nearly full, %d µs with room", full, p50)
	}
	if waits, none := poolWaits(r), poolWaits(free); waits == 0 || none != 0 {
		t.Fatalf("%d batches traced waiting for the nearly full pool, %d for the free one", waits, none)
	}
}
