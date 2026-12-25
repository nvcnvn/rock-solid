package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// newGrantRun commits pool 1, one copy with the given write_limit on one disk per live count, disk
// i+1 on node i, each of blocks with a log reserve and live blocks, hears their sizes and a fill
// FillCover after the leader started, starts n sessions, reports its PGs recovered and hears a
// fill FillCover after that.
func newGrantRun(t *testing.T, blocks, reserve uint64, limit uint8, n int, live ...uint64) *grantRun {
	return newGrantRunOf(t, 1, blocks, reserve, limit, n, live...)
}

// newGrantRunOf is newGrantRun with pool 1 keeping the given copies, under a min_live of 1.
func newGrantRunOf(t *testing.T, copies int, blocks, reserve uint64, limit uint8, n int, live ...uint64) *grantRun {
	r := &grantRun{ctlRun: newCtlRun(t), blocks: blocks, reserve: reserve, live: live}
	for i, l := range live {
		r.in.Disks = append(r.in.Disks, chunkstore.Disk{ID: uint32(i + 1), Node: uint32(i), Blocks: blocks, Live: l})
	}
	sp := chunkstore.PoolSpec{Replicas: &copies, MinLive: new(1), WriteLimit: &limit, PGCount: new(uint32(8))}
	if err := r.ctl.SetPool(1, sp, r.in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(r.inputs())
	r.opened()
	r.tick(FillCover)
	r.fills()
	r.sess = r.startSessions(n)
	r.recovered()
	r.tick(FillCover)
	r.fills()
	r.flushed, r.from = make([]uint64, n), make([]Issuer, n)
	return r
}

// A failover with a node stopped: the new leader never hears the node's disk size, and once the
// disk is down the pool's grants and available figure are what the other disks allow, as before
// the failover, not 0. Before the disk is down the pool is not ready, and the leader says since
// when and which disk's size it waits on.
func TestAStoppedNodesUnsizedDiskKeepsGrants(t *testing.T) {
	r := newGrantRun(t, gb(1000), 8*mib(64), 90, 1, gb(500), gb(500), gb(500))
	before := r.rounds(1, []uint64{mib(10)}, []uint64{0})[0]
	fig, _, ok := r.ctl.Capacity(1)
	if !ok {
		t.Fatal("not ready before the failover")
	}
	avail := fig.Available
	r.failover()
	r.hearAll()
	delete(r.reports, 2)
	r.in.Disks[2].Blocks = 0
	r.live = r.live[:2]
	r.opened()
	r.fills()
	r.run(chunkstore.NodeDownAfter/2, 2)
	r.fills()
	if _, _, ok := r.ctl.Capacity(1); ok {
		t.Fatal("ready with disk 3 up and unsized")
	}
	since, unsized, ok := r.ctl.Unready(1, nil)
	if !ok || !slices.Equal(unsized, []uint32{3}) || since >= r.now {
		t.Fatalf("not ready since %d at %d, unsized %v", since, r.now, unsized)
	}
	r.run(chunkstore.NodeDownAfter/2+FillCover, 2)
	r.fills()
	r.tick(FillCover)
	r.fills()
	if r.disk(3).Up {
		t.Fatal("disk 3 is not down")
	}
	fig, _, ok = r.ctl.Capacity(1)
	if !ok {
		t.Fatal("the pool is not ready")
	}
	if _, unsized, _ := r.ctl.Unready(1, nil); !slices.Equal(unsized, []uint32{3}) {
		t.Fatalf("ready, unsized %v", unsized)
	}
	if fig.Available == 0 {
		t.Fatalf("available 0 with disk 3 unsized; %d before the failover", avail)
	}
	if n, _ := r.ctl.Unheard(1); n != 1 || r.ctl.WritesWait(1) {
		t.Fatalf("%d mounts not heard from, want 1; writes to a pool with room wait for them: %v", n, r.ctl.WritesWait(1))
	}
	r.beat(0, PoolBeat{Ask: mib(10)})
	r.fills()
	if g := r.beat(0, PoolBeat{Ask: mib(10), Held: mib(10)}); g == 0 {
		t.Fatalf("granted 0 with disk 3 unsized; %v MiB before the failover", inMiB([]uint64{before}))
	}
}

// While the table moves a PG, the leader raises no grant: a session's larger ask is held at the
// grant it holds and a session new to the pool gets none, until the table is Recovered() and every
// up disk's fill arrived FillCover after the step that saw it so, as one before can predate the
// last copies.
func TestNoGrantIsRaisedBeforeRecovery(t *testing.T) {
	r := newGrantRun(t, gb(1000), 8*mib(64), 90, 2, gb(500), gb(500))
	g := r.beat(0, PoolBeat{Ask: mib(10)})
	if g != mib(10) {
		t.Fatalf("granted %v MiB of 10 on a recovered table", inMiB([]uint64{g}))
	}
	r.in.Moves = 8
	if err := r.ctl.Drain(1, true); err != nil {
		t.Fatal(err)
	}
	for r.settle(r.inputs()) {
	}
	if r.ctl.Table().Pools[0].Recovered() {
		t.Fatal("the drain moved no PG")
	}
	if g = r.beat(0, PoolBeat{Ask: mib(20), Held: g}); g != mib(10) {
		t.Fatalf("a raise to %v MiB granted while the table recovers", inMiB([]uint64{g}))
	}
	if g1 := r.beat(1, PoolBeat{Ask: mib(20)}); g1 != 0 {
		t.Fatalf("a new session granted %v MiB while the table recovers", inMiB([]uint64{g1}))
	}
	r.recovered()
	r.fills()
	if g = r.beat(0, PoolBeat{Ask: mib(20), Held: g}); g != mib(10) {
		t.Fatalf("a raise to %v MiB granted on fills from before the table recovered", inMiB([]uint64{g}))
	}
	r.tick(FillCover)
	r.fills()
	if g = r.beat(0, PoolBeat{Ask: mib(20), Held: g}); g != mib(20) {
		t.Fatalf("granted %v MiB of 20 once fills covered the recovery", inMiB([]uint64{g}))
	}
}

// The default rep3 pool on three nodes with one away: its disk is down and its PGs, with no disk
// to refill onto, are never recovered, but their primaries report no up member lacking copies, so
// the leader raises grants and grants a session new to the pool, and grants nothing more once a
// primary reports an up member short.
func TestARep3PoolWithANodeAwayKeepsGranting(t *testing.T) {
	r := newGrantRunOf(t, 3, gb(1000), 8*mib(64), 90, 2, gb(500), gb(500), gb(500))
	g := r.beat(0, PoolBeat{Ask: mib(10)})
	delete(r.reports, 2)
	r.live = r.live[:2]
	r.run(chunkstore.NodeDownAfter+FillCover, 2)
	for r.settle(r.inputs()) {
	}
	if r.disk(3).Up {
		t.Fatal("disk 3 is not down")
	}
	pgs := r.ctl.Table().Pools[0].PGs
	lead := func(short func(m chunkstore.Member) bool) {
		for i, e := range pgs {
			l := chunkstore.LeadState{PG: core.PGID{Pool: 1, Index: uint32(i)}, PGCount: uint32(len(pgs)), Interval: e.Interval, Active: true}
			for p, m := range e.Members {
				if short(m) {
					l.Short |= 1 << p
				}
			}
			if l.Short != 0 {
				l.Lacking = 1
			}
			r.leads(0, l)
		}
		for r.settle(r.inputs()) {
		}
	}
	lead(func(m chunkstore.Member) bool { return m.Disk == 3 })
	r.tick(FillCover)
	r.fills()
	if g = r.beat(0, PoolBeat{Ask: mib(20), Held: g}); g != mib(20) {
		t.Fatalf("granted %v MiB of 20 with disk 3 down", inMiB([]uint64{g}))
	}
	if g1 := r.beat(1, PoolBeat{Ask: mib(20)}); g1 == 0 {
		t.Fatal("a new session granted nothing with disk 3 down")
	}
	lead(func(m chunkstore.Member) bool { return m.Disk != 1 })
	if g = r.beat(0, PoolBeat{Ask: mib(30), Held: g}); g != mib(20) {
		t.Fatalf("a raise to %v MiB granted with an up member short", inMiB([]uint64{g}))
	}
}

// A table that moves a pool's PGs holds its grants from its commit, though the next grant step has
// not run yet and answers already carry the table's epoch: a primary as of that epoch may copy at
// once.
func TestARaiseWaitsForAMoveCommittedBeforeTheNextGrantStep(t *testing.T) {
	r := newGrantRun(t, gb(1000), 8*mib(64), 90, 1, gb(500), gb(500))
	g := r.beat(0, PoolBeat{Ask: mib(10)})
	r.tick(FillCover)
	r.fills()
	r.in.Moves = 8
	if err := r.ctl.Drain(1, true); err != nil {
		t.Fatal(err)
	}
	before := r.ctl.Table().Epoch
	in := r.inputs()
	in.Now = r.now
	if !r.propose(in) {
		t.Fatal("nothing proposed")
	}
	if a := r.answer(); a.Err != nil || a.Result.FailedCheck >= 0 {
		t.Fatalf("answered %+v", a)
	}
	r.c.agree()
	if r.ctl.Table().Epoch == before || r.ctl.Table().Pools[0].Recovered() {
		t.Fatal("no move committed")
	}
	var m Membership
	r.ctl.Membership(r.at(), &m, func(d *DiskEntry) (core.NodeID, bool) { return core.NodeID{Node: d.Node}, true })
	if g2 := r.beat(0, PoolBeat{Ask: mib(20), Held: g}); g2 > g {
		t.Fatalf("grant raised from %d to %d MiB after an answer as of epoch %d went out", g/mib(1), g2/mib(1), m.Epoch)
	}
}

// A leader that loses its lease and regains it has its pool not ready from the lease's loss, not
// from when the pool last turned ready, so status waits its grace on that age before it names the
// pool not ready.
func TestALostLeaseAgesThePoolsUnreadinessFromTheLoss(t *testing.T) {
	r := roomy(t, 1)
	r.tick(20 * sec)
	r.fills()
	lost := r.now
	in := r.inputs()
	in.Leased = false
	r.settle(in)
	r.tick(sec)
	r.fills()
	if _, _, ok := r.ctl.Capacity(1); ok {
		t.Fatal("ready before fills cover the regained lease")
	}
	if since, _, _ := r.ctl.Unready(1, nil); since < lost {
		t.Fatalf("not ready since %d, before the lease was lost at %d", since, lost)
	}
}

// A pool still unready from one lease's loss keeps that age through the next loss and regain: a
// flapping lease does not hide a long-unready pool for another notReadyGrace.
func TestALeaseFlapKeepsAnUnreadyPoolsAge(t *testing.T) {
	r := roomy(t, 1)
	r.tick(20 * sec)
	r.fills()
	in := r.inputs()
	in.Leased = false
	r.settle(in)
	r.tick(sec)
	r.settle(r.inputs())
	first, _, _ := r.ctl.Unready(1, nil)
	r.tick(20 * sec)
	r.settle(r.inputs())
	if _, _, ok := r.ctl.Capacity(1); ok {
		t.Fatal("ready without a fill after the regained lease")
	}
	again := r.now
	in = r.inputs()
	in.Leased = false
	r.settle(in)
	r.tick(sec)
	r.settle(r.inputs())
	if since, _, _ := r.ctl.Unready(1, nil); since != first {
		t.Fatalf("unready since %d after a second flap at %d, was %d", since, again, first)
	}
}
