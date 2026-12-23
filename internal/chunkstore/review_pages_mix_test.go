package chunkstore

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type reviewSeenKey struct {
	disk     int
	pg       core.PGID
	interval uint32
	run      uint64
}

// reviewMix is a cluster changed at random between the pages of its peerings: every whole answer a primary holds must
// be what its member's store said at one single moment of that interval and run.
type reviewMix struct {
	c        *rcluster
	seen     map[reviewSeenKey]map[string]bool
	checked  map[pagedAnswer]bool
	answers  int
	pages    int
	restarts int
	rebuilds int
	ivs      int
	lists    int
	mixed    string
	silent   bool
	rnd      *core.Rand
}

func reviewSay(chunks []ChunkPeer, decided uint32) string {
	s := fmt.Sprint(decided)
	for _, c := range chunks {
		c.Full = false
		s += fmt.Sprintf(" %x:%x/%x/%v/%x/%x/%v", c.Chunk.Hash()>>40, c.Whole, c.Logged, c.Listed, c.Kept, c.Doubt, c.Empty)
	}
	return s
}

func (m *reviewMix) look() {
	c := m.c
	for d, r := range c.reps {
		if r == nil || !c.s.Node(uint32(d)).Up() || !r.st.Serving() {
			continue
		}
		for pi := range r.table.Pools {
			p := &r.table.Pools[pi]
			for i := range p.PGs {
				pg := core.PGID{Pool: p.ID, Index: uint32(i)}
				got, dec, err := r.st.PeerState(pg.Pool, pg.Index, uint32(len(p.PGs)), nil)
				if err != nil {
					continue
				}
				k := reviewSeenKey{d, pg, p.PGs[i].Interval, r.run}
				if m.seen[k] == nil {
					m.seen[k] = map[string]bool{}
				}
				m.seen[k][reviewSay(got, dec)] = true
			}
		}
	}
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		for i := range r.leads {
			l := &r.leads[i]
			if l.peer == nil {
				continue
			}
			for _, rp := range l.peer.replies {
				k := pagedAnswer{n, r.run, l.peer.id, rp.disk, l.interval}
				if m.checked[k] {
					continue
				}
				m.checked[k] = true
				m.answers++
				if len(rp.chunks) > c.sizes.page {
					m.pages++
				}
				s := m.seen[reviewSeenKey{int(rp.disk) - 1, l.pg, l.interval, rp.run}]
				if say := reviewSay(rp.chunks, rp.decided); !s[say] && m.mixed == "" {
					m.mixed = fmt.Sprintf("disk %d holds of disk %d, PG %v interval %d run %x: %s\nwhich its store never said; it said", n+1, rp.disk, l.pg, l.interval, rp.run, say)
					for x := range s {
						m.mixed += "\n  " + x
					}
				}
			}
		}
	}
}

func (m *reviewMix) steps(n int) {
	for range n {
		if !m.c.step() {
			return
		}
		m.look()
		if m.rnd.Below(6) == 0 {
			m.between()
		}
	}
}

// between changes a member some primary holds the first pages of, and not the last: it lists a chunk it holds whole,
// numbered as dropLeft numbers its drops, or its node restarts, or its store rebuilds its index.
func (m *reviewMix) between() {
	c := m.c
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		for i := range r.leads {
			l := &r.leads[i]
			if l.peer == nil {
				continue
			}
			for _, g := range l.peer.gathers {
				d := int(g.disk) - 1
				o := c.reps[d]
				if g.page == 0 || !c.s.Node(uint32(d)).Up() || !o.st.Serving() || len(o.st.persists) > 0 {
					continue
				}
				switch k := m.rnd.Below(12); {
				case k == 0 && d != n:
					m.restarts++
					c.s.CrashRandom(uint32(d))
					c.s.Restart(uint32(d))
				case k == 1:
					m.rebuilds++
					c.rebuildIndex(d)
				default:
					_, e := o.table.entry(l.pg)
					cs, _, err := o.st.PeerState(l.pg.Pool, l.pg.Index, uint32(len(o.table.Pools[0].PGs)), nil)
					if err != nil || e.Interval != l.interval || len(cs) == 0 {
						continue
					}
					ch := cs[m.rnd.Below(uint64(len(cs)))].Chunk
					if x, ok := o.st.ix.Chunk(l.pg.Pool, ch); ok && x.ListedIn == 0 && x.Whole != 0 && x.Whole == x.Version {
						x.Listed, x.ListedIn = x.Whole, e.Interval
						o.st.ix.putChunk(l.pg.Pool, ch, x)
						if !m.silent {
							o.pager.answerNo++
						}
						m.lists++
					}
				}
				return
			}
		}
	}
}

type reviewMixOpts struct {
	staleTable bool // a restarted node's first table may be the one before the newest
	plant      func(*replicaPlants)
	silent     bool // the changes between pages leave the answer's number as it was
}

func runReviewMix(t *testing.T, seed uint64, o reviewMixOpts) *reviewMix {
	set := sim.DefaultSettings()
	set.NetJitter = 2000
	const pgs = 2
	tbl := rtable(pgs, 2)
	for i := range tbl.Pools[0].PGs {
		tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	}
	tbl.Pools = append(tbl.Pools, PoolTable{ID: testPool + 1, Replicas: 1, MinLive: 1, PGs: []PGEntry{{Members: []Member{{Disk: 4}}, Interval: 1}}})
	c := newRClusterOn(t, tbl, sim.New(seed, set))
	if o.plant != nil {
		o.plant(&c.replicaPlants)
		for _, r := range c.reps {
			o.plant(&r.plant)
		}
	}
	c.inv.Off(invWholePages)
	m := &reviewMix{c: c, seen: map[reviewSeenKey]map[string]bool{}, checked: map[pagedAnswer]bool{}, silent: o.silent, rnd: core.NewRand(seed*7919 + 1)}
	rnd := core.NewRand(seed * 7919)
	n := func(k int) int { return int(rnd.Below(uint64(k))) }
	write := func() {
		pg := core.PGID{Pool: testPool, Index: uint32(n(pgs))}
		off := uint32(n(6)) * core.BlockSize
		c.write(pg, chunkIn(pg, pgs, uint32(n(14))), off, []byte{byte(n(250) + 1)})
	}
	for i := range uint32(28) {
		pg := core.PGID{Pool: testPool, Index: i % pgs}
		c.until(c.write(pg, chunkIn(pg, pgs, i/pgs), 0, []byte{1}))
	}
	down := map[uint32]int{}
	old := c.table
	bump := func() {
		old = c.table
		m.ivs++
		swap := n(5) == 0
		dn := -1
		if n(3) == 0 {
			dn = n(3)
		}
		c.publish(c.next(func(t *Table) {
			for i := range uint32(pgs) {
				pg := core.PGID{Pool: testPool, Index: i}
				_, e := t.entry(pg)
				setInterval(t, pg, e.Interval+1)
				for j := range e.Members {
					e.Members[j].Mark = MarkUp
					if j == dn {
						e.Members[j].Mark = MarkDown
					}
				}
				if swap {
					j := n(3)
					have := map[uint32]bool{}
					for _, x := range e.Members {
						have[x.Disk] = true
					}
					for d := uint32(1); d <= 4; d++ {
						if !have[d] {
							e.Members[j].Disk = d
							break
						}
					}
				}
			}
		}), false)
	}
	for round := 0; round < 8 && m.mixed == ""; round++ {
		for range n(6) {
			write()
		}
		m.steps(n(60))
		bump()
		for range 3 + n(6) {
			m.steps(1 + n(25))
			switch d := uint32(n(4)); n(7) {
			case 0, 1:
				if down[d] == 0 && c.s.Node(d).Up() {
					m.restarts++
					c.s.CrashRandom(d)
					now := c.table
					if o.staleTable && n(2) == 0 {
						c.table = old
					}
					c.s.Restart(d)
					m.steps(1)
					c.table = now
					m.steps(n(20))
					c.call(int(d), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, now, out) })
				}
			case 2:
				if c.s.Node(d).Up() && c.reps[d].st.Serving() {
					m.rebuilds++
					c.rebuildIndex(int(d))
				}
			case 3:
				bump()
			case 4, 5:
				write()
			}
		}
		if len(c.asks) > 0 {
			c.asks = nil
			bump()
		}
		m.steps(600)
		if n(3) == 0 {
			for end := c.s.Time() + 1_100_000; c.s.Time() < end && c.step(); {
				m.look()
			}
		}
		m.steps(300)
	}
	return m
}

func reviewSeeds(d int) (uint64, uint64) {
	first, _ := strconv.ParseUint(os.Getenv("REVIEW_FIRST"), 10, 64)
	n, err := strconv.ParseUint(os.Getenv("REVIEW_SEEDS"), 10, 64)
	if err != nil {
		n = uint64(d)
	}
	return first, first + n
}

func reviewMixRun(t *testing.T, o reviewMixOpts) (mixed int) {
	var sum reviewMix
	first, end := reviewSeeds(20)
	for seed := first; seed < end; seed++ {
		m := runReviewMix(t, seed, o)
		sum.answers, sum.pages, sum.restarts, sum.rebuilds, sum.ivs = sum.answers+m.answers, sum.pages+m.pages, sum.restarts+m.restarts, sum.rebuilds+m.rebuilds, sum.ivs+m.ivs
		sum.lists += m.lists
		if m.mixed != "" {
			mixed++
			if mixed == 1 {
				t.Logf("seed %d: %s", seed, m.mixed)
			}
		}
	}
	t.Logf("%d seeds: %d answers put together, %d of more than one page, %d restarts, %d rebuilds, %d changes, %d intervals; mixed in %d seeds", end-first, sum.answers, sum.pages, sum.restarts, sum.rebuilds, sum.lists, sum.ivs, mixed)
	return mixed
}

func TestReviewAnswersAreOfOneMoment(t *testing.T) {
	if n := reviewMixRun(t, reviewMixOpts{}); n > 0 {
		t.Fatalf("answers of no single moment in %d seeds", n)
	}
}

// Its check fails when the run and number are ignored, so it can see a mix.
func TestReviewMixRunSeesAMix(t *testing.T) {
	if n := reviewMixRun(t, reviewMixOpts{plant: func(p *replicaPlants) { p.mixAnswers = true }}); n == 0 {
		t.Fatal("mixAnswers was not seen")
	}
}

func TestReviewMixRunSeesASilentChange(t *testing.T) {
	if n := reviewMixRun(t, reviewMixOpts{silent: true}); n == 0 {
		t.Fatal("a silent change was not seen")
	}
}

func TestReviewAnswersAreOfOneMomentThoughARestartedNodeStartsOnTheTableBefore(t *testing.T) {
	if n := reviewMixRun(t, reviewMixOpts{staleTable: true}); n > 0 {
		t.Fatalf("answers of no single moment in %d seeds", n)
	}
}
