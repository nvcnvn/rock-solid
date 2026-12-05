package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// twoPools is a grant run of n sessions on one 32 GB disk at 80% under pool 1's 90% write_limit,
// with pool 2 under an 85% write_limit beside it, both ready and pool 1 recovered.
func twoPools(t *testing.T, n int) *grantRun {
	r := newGrantRun(t, gb(32), 8*mib(4), 90, n, gb(25.6))
	one, limit := 1, uint8(85)
	if err := r.ctl.SetPool(2, chunkstore.PoolSpec{Replicas: &one, MinLive: &one, WriteLimit: &limit, PGCount: new(uint32(8))}, r.in.Disks); err != nil {
		t.Fatal(err)
	}
	for r.settle(r.inputs()) {
	}
	r.tick(FillCover)
	r.fills()
	return r
}

// healPool reports the PGs of the table's j-th pool activated and recovered.
func (r *ctlRun) healPool(j int) {
	var rp chunkstore.Report
	pt := &r.ctl.Table().Pools[j]
	for i, e := range pt.PGs {
		f := chunkstore.PGReport{PGFields: chunkstore.PGFields{Epoch: r.ctl.Table().Epoch, PG: core.PGID{Pool: pt.ID, Index: uint32(i)}, Interval: e.Interval}, PGCount: uint32(len(pt.PGs))}
		rp.Activations, rp.Recovered = append(rp.Activations, f), append(rp.Recovered, f)
	}
	r.ctl.Report(&rp)
}

// recoverPool2 reports pool 2's PGs recovered and steps the leader until the fills cover it.
func (r *grantRun) recoverPool2() {
	for range 3 {
		r.healPool(1)
		r.recover()
	}
	if !r.ctl.Table().Pools[1].Recovered() {
		r.t.Fatalf("pool 2 not recovered: %+v", r.ctl.Table().Pools[1].PGs)
	}
	r.tick(FillCover)
	r.fills()
}

// poolOf is the pool session i asks of in a two-pool run: the first half pool 1, the rest pool 2.
func poolOf(i, n int) core.PoolID { return core.PoolID(1 + 2*i/n) }

// Three sessions in each of two pools on one disk ask 256 MiB each: each pool alone could promise
// the disk's whole g_d ÷ 3, but together their grants keep (1 + k) × Σ within the smaller of the
// pools' gaps, pool 1's under its higher write_limit, as a refill's room check sums them.
func TestTwoPoolsOnOneDiskShareItsGap(t *testing.T) {
	const n = 6
	r := twoPools(t, n)
	r.recoverPool2()
	gs := make([]uint64, n)
	for range 3 {
		for r.settle(r.inputs()) {
		}
		for i := range gs {
			gs[i] = r.beat(i, PoolBeat{Pool: poolOf(i, n), Ask: mib(256), Held: gs[i]})
		}
	}
	gap := gb(32) - gb(32)*90/100 - 8*mib(4)
	if g := r.ctl.poolGrant(1).gap; g != gap {
		t.Fatalf("pool 1's g_d is %d blocks, want %d", g, gap)
	}
	if s := r.ctl.Granted(1) + r.ctl.Granted(2); (1+ReuseBudget)*s > gap || s < gap/3-10 {
		t.Fatalf("grants %v MiB, Σ %d blocks against g_d ÷ 3 = %d", inMiB(gs), s, gap/3)
	}
}

// While pool 2 may still copy to the disk it shares with pool 1, pool 1 grants a session new to
// it nothing, and it grants once a fill covers the end of the copying.
func TestACopyingPoolHoldsTheRaisesOfAPoolSharingItsDisk(t *testing.T) {
	r := twoPools(t, 1)
	if g := r.beat(0, PoolBeat{Ask: mib(10)}); g != 0 {
		t.Fatalf("pool 1 granted %v MiB while pool 2 may copy to its disk", inMiB([]uint64{g}))
	}
	r.recoverPool2()
	if g := r.beat(0, PoolBeat{Ask: mib(10)}); g != mib(10) {
		t.Fatalf("pool 1 granted %v MiB of 10 once pool 2 recovered", inMiB([]uint64{g}))
	}
}

// Pool 1's three sessions take their whole asks of a disk both pools share, then pool 2's three
// ask 256 MiB each: what the disk cap leaves pool 2 is divided between them max-min fairly, as
// within one pool, not taken whole by the first to ask.
func TestAPoolDividesWhatTheSharedDiskCapLeavesIt(t *testing.T) {
	const n = 6
	r := twoPools(t, n)
	r.recoverPool2()
	gs := make([]uint64, n)
	for range 3 {
		for r.settle(r.inputs()) {
		}
		for i := range gs {
			gs[i] = r.beat(i, PoolBeat{Pool: poolOf(i, n), Ask: mib(256), Held: gs[i]})
		}
		r.tick(sec)
		r.fills()
	}
	if lo, hi := slices.Min(gs[n/2:]), slices.Max(gs[n/2:]); hi > lo+mib(1) {
		t.Fatalf("pool 2's sessions hold %v MiB of what pool 1's %v leave", inMiB(gs[n/2:]), inMiB(gs[:n/2]))
	}
}

// A disk of the smallest size a node takes, 256 MiB, reports the reserve its log at the default
// config scaled to it leaves (its blocks less DefaultRoom), and the leader grants on it under the
// default write_limit.
func TestADiskJustOverTheReserveBoundGetsGrants(t *testing.T) {
	const size = 256 << 20
	blocks := uint64(size / core.BlockSize)
	r := newGrantRun(t, blocks, blocks-chunkstore.DefaultRoom(size), chunkstore.DefaultWriteLimit(size), 1, 0)
	if gs := r.rounds(3, []uint64{mib(4)}, []uint64{0}); gs[0] == 0 {
		t.Fatalf("no grant on a %d MiB disk at write_limit %d%%, room %d of %d blocks", size>>20, chunkstore.DefaultWriteLimit(size), chunkstore.DefaultRoom(size), blocks)
	}
}
