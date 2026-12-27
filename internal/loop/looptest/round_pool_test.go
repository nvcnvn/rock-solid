package looptest

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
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
		if _, ok := owner.PoolWait(node.Context().Now); ok {
			break
		}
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

// A batch that waits for room its disk owner never frees, held by a buffer no round returns,
// fails its records once it has waited loop.PoolWaitLimit, rather than stop every later batch of
// its loop to that disk for good (issue #32): the next batch, which fits, is written.
func TestABatchStarvedOfItsOwnersPoolFailsItsRecords(t *testing.T) {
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
	if _, err := ownPool.Alloc(ownPool.Available() - 64<<10); err != nil {
		t.Fatal(err)
	}
	big := &stub{l: prod, pool: prodPool, size: 128 << 10}
	small := &stub{l: prod, pool: prodPool}
	big.id = prod.AddShard(big, lg)
	small.id = prod.AddShard(small, lg)
	big.propose(0)
	for s.Step() {
		if _, ok := owner.PoolWait(node.Context().Now); ok {
			break
		}
	}
	small.propose(node.Context().Now)
	for s.Step() {
	}
	if !errors.Is(big.err, loop.ErrBatchStarved) || big.flight != 0 {
		t.Fatalf("the batch the owner's pool never has room for: err %v, %d in flight", big.err, big.flight)
	}
	if small.err != nil || small.durable != 1 {
		t.Fatalf("the batch behind it: err %v, %d durable", small.err, small.durable)
	}
	if w, ok := owner.PoolWait(node.Context().Now); ok || prodPool.Live() != 0 || owner.StarvedBatches() != 1 {
		t.Fatalf("the owner's pool wait is %+v, %v, %d batches starved; the producer keeps %d buffers", w, ok, owner.StarvedBatches(), prodPool.Live())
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

// A MetaStore replica on a loop other than its disk's owner whose round waits a minute for room
// in the owner's pool, held meanwhile, had nothing written: like a round failed for room
// (ErrNoSpace) it starts again on its storage, rather than stop for good on a shortage that ends.
func TestAMetaReplicaWhoseRoundStarvesOfItsOwnersPoolStartsAgain(t *testing.T) {
	sh := newMetaShards(t, storetest.Config(), 0)
	sh.tick()
	sh.propose(0, 1, 100)
	rep := sh.reps[0]
	before := rep.a.Shard()
	pool := sh.pool.(interface {
		core.BufPool
		Available() int
	})
	var held []core.IOBuf
	for pool.Available() > 0 {
		b, err := pool.Alloc(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, b)
	}
	sh.propose(0, 1, 100)
	for _, b := range held {
		pool.Free(b)
	}
	sh.r.Settle()
	if err := rep.a.Err(); err != nil {
		t.Fatalf("the replica stopped for good with %v", err)
	}
	if rep.a.Shard() == before {
		t.Fatal("the replica neither stopped nor started again: its round never failed")
	}
}

// A batch that starved leaves its loop's later batches as they were: each reusing its slot is
// told durable, and one that waits again for the owner's pool waits PoolWaitLimit afresh, then
// is written once the room frees.
func TestAStarvedBatchLeavesNoMarkOnItsLoopsLaterBatches(t *testing.T) {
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
	hold, err := ownPool.Alloc(ownPool.Available() - 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	big := &stub{l: prod, pool: prodPool, size: 128 << 10}
	small := &stub{l: prod, pool: prodPool}
	big.id = prod.AddShard(big, lg)
	small.id = prod.AddShard(small, lg)
	big.propose(0)
	for s.Step() {
		if _, ok := owner.PoolWait(node.Context().Now); ok {
			break
		}
	}
	small.propose(node.Context().Now)
	for s.Step() {
	}
	if !errors.Is(big.err, loop.ErrBatchStarved) {
		t.Fatalf("the starved batch: err %v", big.err)
	}
	for range 3 {
		small.propose(node.Context().Now)
		for s.Step() {
		}
	}
	if small.err != nil || small.durable != 4 {
		t.Fatalf("the batches after the starved one: err %v, %d of 4 durable", small.err, small.durable)
	}
	big.err = nil
	big.propose(node.Context().Now)
	for s.Step() {
		if _, ok := owner.PoolWait(node.Context().Now); ok {
			break
		}
	}
	if w, ok := owner.PoolWait(node.Context().Now); !ok || w.Age >= loop.PoolWaitLimit || big.err != nil {
		t.Fatalf("a batch waiting again: pool wait %+v %v, err %v", w, ok, big.err)
	}
	ownPool.Free(hold)
	for s.Step() {
	}
	if big.err != nil || big.durable != 2 {
		t.Fatalf("the batch that waited again once room freed: err %v, %d told (the starved one counts)", big.err, big.durable)
	}
}

func poolWaits(r *roundRig) int {
	n := 0
	for _, rec := range r.records(len(r.loops) - 1) {
		if rec.Name == trace.EvPoolWait {
			n++
		}
	}
	return n
}

// TestRoundWaitingBatchesShareTheOwnerPool fills the owner's pool, but for 20 blocks, under 16
// shards on the owner and 16 on a producer loop: a batch that waits for room is retried every
// pass, and every proposal on both loops becomes durable.
func TestRoundWaitingBatchesShareTheOwnerPool(t *testing.T) {
	seeds.Find(t, 1, seeds.For(100, 300), "a batch that waited for room in the owner's pool", func(seed uint64) bool { return poolShared(t, seed) > 0 })
}

func poolShared(t *testing.T, seed uint64) (waits int) {
	r := newRoundRig(t, seed, 1, 16, 200, 20, 0)
	owner := r.loops[1]
	var own []*stub
	for range 16 {
		st := &stub{l: owner, pool: r.pools[1], lat: &r.lat, early: &r.early, log: r.log, waits: true}
		st.id = owner.AddShard(st, r.lg)
		own = append(own, st)
	}
	r.ms[1].shards, r.ms[1].left = own, 200
	owner.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: 1})
	pool := r.pools[1].(*sim.Pool)
	if _, err := pool.Alloc(pool.Available() - 20*core.BlockSize); err != nil {
		t.Fatal(err)
	}
	r.run(t)
	for _, st := range append(own, r.shards[0]...) {
		if st.err != nil || st.queued != 0 || st.flight != 0 {
			t.Fatalf("shard %d: err %v, %d queued, %d in flight", st.id, st.err, st.queued, st.flight)
		}
	}
	return poolWaits(r)
}
