package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// reviewLive runs PGs of n members over 5 disks through silence, slow links, restarts and removals while they peer with
// one place, two pages a window, and reports how long after the last fault and table every PG took to be active.
func reviewLive(t *testing.T, seed uint64, n int) core.Tick {
	const pgs, disks = 8, 5
	rnd := core.NewRand(seed*31 + uint64(n))
	below := func(k int) int { return int(rnd.Below(uint64(k))) }
	tbl := Table{Epoch: 1, Pools: []PoolTable{{ID: testPool, Replicas: uint8(n), MinLive: uint8(min(2, n-1))}}}
	for i := range pgs {
		var ms []Member
		for k := range n {
			ms = append(ms, Member{Disk: uint32((i*3+k)%disks) + 1})
		}
		tbl.Pools[0].PGs = append(tbl.Pools[0].PGs, PGEntry{Members: ms, Interval: 1})
	}
	c := newRClusterOn(t, tbl, sim.New(seed, sim.DefaultSettings()))
	c.sizes = peerSizes{page: 2, part: 2, window: 2, pgs: 1}
	for _, r := range c.reps {
		r.pager.peerSizes = c.sizes
	}
	for i := range uint32(pgs * 7) {
		pg := core.PGID{Pool: testPool, Index: i % pgs}
		c.until(c.write(pg, chunkIn(pg, pgs, i/pgs), 0, []byte{1}))
	}
	c.settle()
	silent := map[int]Kind{}
	c.drop = func(d int, a *core.Action) bool {
		if a.Kind != core.ActNetSend || len(silent) == 0 {
			return false
		}
		b := slices.Clone(a.Msg.Inline())
		if a.Msg.Buf != core.NoBuf {
			b = append(b, c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf)...)
		}
		k, ok := silent[d]
		return ok && len(b) > 1 && Kind(b[1]) == k
	}
	next := func(final bool) {
		c.asks = nil
		c.publish(c.next(func(t *Table) {
			for i := range uint32(pgs) {
				pg := core.PGID{Pool: testPool, Index: i}
				_, e := t.entry(pg)
				setInterval(t, pg, e.Interval+1)
				for j := range e.Members {
					e.Members[j].Mark = MarkUp
				}
				if !final && below(3) == 0 {
					e.Members[below(n)].Mark = MarkDown
				}
				if !final && n < disks && below(4) == 0 {
					j := below(n)
					for d := uint32(1); d <= disks; d++ {
						if !slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == d }) {
							e.Members[j].Disk = d
							break
						}
					}
				}
			}
		}), false)
	}
	for range 6 {
		next(false)
		for range 5 {
			c.runFor(core.Tick(100 + below(900_000)))
			d := below(disks)
			switch below(6) {
			case 0:
				silent[d] = []Kind{KindPeerReply, KindPersistAck, KindPeer, KindPersist}[below(4)]
			case 1:
				clear(silent)
			case 2:
				c.s.Queue(uint32(d), uint32(below(disks)), core.Tick(below(2_500_000)))
			case 3, 4:
				c.s.CrashRandom(uint32(d))
				c.s.Restart(uint32(d))
			}
		}
	}
	clear(silent)
	for i := range uint32(disks) {
		for j := range uint32(disks) {
			c.s.Queue(i, j, 0)
		}
	}
	c.runFor(6_000_000)
	next(true)
	from := c.s.Time()
	for c.s.Time()-from < 60_000_000 {
		c.runFor(20_000)
		if len(c.asks) > 0 {
			next(true)
		}
		if c.active() {
			return c.s.Time() - from
		}
	}
	for d, r := range c.reps {
		for i := range r.leads {
			if l := &r.leads[i]; !l.active && l.peer != nil {
				t.Logf("disk %d PG %v interval %d on %v decided %v acked %v gathers %+v", d+1, l.pg, l.interval, l.peer.on, l.peer.decided, l.peer.acked, l.peer.gathers)
			}
		}
	}
	t.Errorf("seed %d, %d members: PGs stopped a minute after the last fault", seed, n)
	return 0
}

func TestReviewPGsPeerOnceFaultsEndWhateverHappenedWhileTheyDid(t *testing.T) {
	first, end := reviewSeeds(4)
	for n := 2; n <= 5; n++ {
		t.Run(string(rune('0'+n)), func(t *testing.T) {
			t.Parallel()
			var most core.Tick
			for seed := first; seed < end; seed++ {
				most = max(most, reviewLive(t, seed, n))
			}
			t.Logf("%d members, %d seeds: every PG active within %d ms", n, end-first, most/1000)
		})
	}
}

// A disk whose answers all come 1.5 s late, past the time a page is asked for again, slows only the PGs it is in.
func TestReviewASlowDiskSlowsOnlyItsPGs(t *testing.T) {
	const pgs = 16
	tbl := rtable(pgs, 2)
	for i := range tbl.Pools[0].PGs {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3 + uint32(i%2)}}
	}
	c := newRCluster(t, tbl)
	c.sizes = peerSizes{page: 2, part: 2, window: 4, pgs: 4}
	for _, r := range c.reps {
		r.pager.peerSizes = c.sizes
	}
	for i := range uint32(pgs * 9) {
		pg := core.PGID{Pool: testPool, Index: i % pgs}
		c.until(c.write(pg, chunkIn(pg, pgs, i/pgs), 0, []byte{1}))
	}
	c.settle()
	c.s.Queue(2, 0, 1_500_000)
	c.publish(c.next(func(t *Table) {
		for i := range uint32(pgs) {
			setInterval(t, core.PGID{Pool: testPool, Index: i}, 2)
		}
	}), false)
	from, done := c.s.Time(), map[int]core.Tick{}
	for c.s.Time()-from < 60_000_000 && len(done) < pgs {
		c.runFor(10_000)
		for i := range pgs {
			if _, ok := done[i]; !ok && c.pgActive(&c.table.Pools[0], i) {
				done[i] = c.s.Time() - from
			}
		}
	}
	var fast, slow core.Tick
	for i := range pgs {
		at, ok := done[i]
		if !ok {
			t.Errorf("PG %d is still stopped after a minute", i)
		}
		if i%2 == 0 {
			slow = max(slow, at)
		} else {
			fast = max(fast, at)
		}
	}
	t.Logf("PGs without the slow disk active within %d ms, those with it within %d ms", fast/1000, slow/1000)
	if fast > 4_000_000 {
		t.Errorf("PGs without the slow disk waited %d ms", fast/1000)
	}
}
