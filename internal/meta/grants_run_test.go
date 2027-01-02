package meta

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invGrantFlush = "no flush under a grant is refused for space"
	invGrantRoom  = "what daemons can still land under their grants fits every disk above the higher of its fill and write_limit"
	invGrantHeld  = "the leader counts each daemon at no less than the grant it holds and what it has buffered"
	invGrantCap   = "every nonzero grant keeps (1 + k) × (the others' count + grant) + F within the smallest gap and 2 × (the others' count + grant) + F within available"
)

// overCap is why a grant g to session in pool p, the leader's counts and F as they stand, would
// break invGrantCap: on a disk of the pool, (1 + k) × the counts of every pool on it + their F past
// the smallest of their gaps, or 2 × the pool's count + its F past its available figure; or a
// pool's running total that is not what it counts.
func (c *Control) overCap(p core.PoolID, session, g uint64, now core.Tick) error {
	for i := range c.pgrants {
		if q := &c.pgrants[i]; !c.stale && q.total != c.counted(q.id, 0) {
			return fmt.Errorf("pool %d totals %d, counts %d at %v", q.id, q.total, c.counted(q.id, 0), now)
		}
	}
	pg := c.poolGrant(p)
	if mounts, blocks := c.Unheard(p); blocks > c.counted(p, 0) || blocks > uint64(mounts)*WritebackBuffer {
		return fmt.Errorf("pool %d counts %d, %d of them for %d mounts not heard from at %v", p, c.counted(p, 0), blocks, mounts, now)
	}
	own := c.counted(p, session) + g
	if f := pg.flushed(); 2*own+f > pg.room {
		return fmt.Errorf("pool %d: others and grant %d, F %d: available %d at %v", p, own, f, pg.room, now)
	}
	for _, d := range pg.gaps {
		gap, f, sum := d.gap, uint64(0), uint64(0)
		for i := range c.pgrants {
			q := &c.pgrants[i]
			if k, ok := slices.BinarySearchFunc(q.gaps, d.disk, cmpGap); ok {
				gap, f = min(gap, q.gaps[k].gap), f+q.flushed()
				if q.id == p {
					sum += own
				} else {
					sum += c.counted(q.id, 0)
				}
			}
		}
		if (1+ReuseBudget)*sum+f > gap {
			return fmt.Errorf("pool %d, disk %d: grants %d, F %d: g_d %d at %v", p, d.disk, sum, f, gap, now)
		}
	}
	return nil
}

// grantDisk is a disk in the grant run, in blocks: its size, log reserve and write_limit level,
// its live blocks, and the fill its cleaner frees space down to.
type grantDisk struct{ blocks, reserve, limit, live, target uint64 }

// land lands b blocks on d, a granted flush up to its size less its reserve and a write through
// up to its write_limit level, and reports whether d took them.
func (d *grantDisk) land(b uint64, granted bool) bool {
	top := d.limit
	if granted {
		top = d.blocks - d.reserve
	}
	if d.live+b > top {
		return false
	}
	d.live += b
	return true
}

// grantDaemon is a client daemon in the grant run: its session's heartbeats, the leader it sends
// them to and when it learns a new one, its grants (GrantClient), its pool, and the most it writes
// and flushes per step; it asks for a second of its writes. A dead daemon is cut off from the
// leader but not from storage, and an idle one writes nothing new.
type grantDaemon struct {
	sessClient
	to                   int
	learn, next          core.Tick
	gc                   GrantClient
	pool                 core.PoolID
	dead, fenced, idle   bool
	writeRate, flushRate uint64
	// served is the last time it held a grant or sent a heartbeat asking for none.
	served core.Tick
	// inc is the session's incarnation, one more for each daemon killed, and first the living one's first request.
	inc, first uint64
}

// landable is the most g can still land under its grant: what it holds buffered, or what its
// reuse budget leaves.
func (g *grantDaemon) landable() uint64 {
	c := clientGrant{}
	if i := slices.IndexFunc(g.gc.pools, func(c clientGrant) bool { return c.pool == g.pool }); i >= 0 {
		c = g.gc.pools[i]
	}
	used, budget := c.flushed-c.since, (1+ReuseBudget)*c.grant
	return max(c.buffered, budget-min(used, budget))
}

// grantMsg is a session heartbeat to control-plane node, its answer, or a disk's fill from node.
type grantMsg struct {
	at     core.Tick
	daemon int
	node   int
	kind   int
	beat   SessionBeat
	ans    SessionAnswer
	fill   uint64
}

const (
	grantBeat = iota
	grantReply
	grantFill
)

// grantsRun runs 6 to 10 daemons buffering, flushing and heartbeating against pools 1 to pools
// on 1 to 3 small disks for 60 s, tight with heavier writers, 8 GiB disks and more deaths, through leader failovers with the old leader answering a while, lost and
// delayed heartbeats and fills, primaries reporting each table's PGs recovered at its next step, daemons cut off from the leader that stream under their grants
// until fenced, daemons killed whose successors write on or nothing, and space freed, checking the invariants after every 10 ms step.
func grantsRun(t *testing.T, seed uint64, tight bool, pools int, pl grantPlants, dp grantClientPlants, only ...string) error {
	return grantsRunCalls(t, seed, tight, false, pools, pl, dp, &sim.Calls{}, only...)
}

// grantsRunCalls is grantsRun with calls as its registry of each daemon's heartbeat, by the daemon's
// number: one sends another every second, so with no fault in the run's last 20 s one open for the
// last 10 has hung. late has heartbeats and answers arrive up to lateBy after their time, some twice and so out of
// order, to daemons that write for some seconds and then nothing for some.
func grantsRunCalls(t *testing.T, seed uint64, tight, late bool, pools int, pl grantPlants, dp grantClientPlants, calls *sim.Calls, only ...string) error {
	const step = core.Tick(10_000)
	const faultsEnd, end = 40 * sec, 60 * sec
	// A daemon that asks and holds no grant at the end is given until last, writing calmly so that the
	// asks fit the disks, to hold one: a dead daemon's grant keeps its room until its session is
	// evicted and the fills cover its flushes.
	const last, calmly = faultsEnd + DeadWait + 20*sec, 64
	rng := rand.New(rand.NewPCG(sim.Salted(seed), 9))
	ticks := func(n int) core.Tick { return core.Tick(rng.IntN(n+1)) * step }

	r := newCtlRun(t)
	nd := 1 + rng.IntN(3)
	ds := make([]grantDisk, nd)
	in := ControlInputs{Leased: true}
	for i := range ds {
		d := &ds[i]
		d.blocks = mib(8192) << rng.IntN(5) * (100 + rng.Uint64N(100)) / 100
		if tight {
			d.blocks = mib(8192)
		}
		d.reserve = 8 * mib(4)
		d.limit = d.blocks * 90 / 100
		d.live = d.blocks * (60 + rng.Uint64N(29)) / 100
		d.target = d.live
		in.Disks = append(in.Disks, chunkstore.Disk{ID: uint32(i) + 1, Node: uint32(i), Blocks: d.blocks, Live: d.live})
	}
	deathOdds := 3000
	if tight {
		deathOdds = 300
	}
	gs := make([]*grantDaemon, 6+rng.IntN(5))
	for i, c := range r.startSessions(len(gs)) {
		gs[i] = &grantDaemon{sessClient: *c, to: r.l, next: ticks(100), gc: GrantClient{plant: dp}, writeRate: rng.Uint64N(mib(3)), flushRate: 1 + rng.Uint64N(mib(4))}
		if tight {
			gs[i].writeRate += mib(3)
		}
	}
	for p := range pools {
		one, limit := 1, uint8(90)
		if err := r.ctl.SetPool(core.PoolID(p+1), chunkstore.PoolSpec{Replicas: &one, MinLive: &one, WriteLimit: &limit, PGCount: new(uint32(8))}, in.Disks); err != nil {
			t.Fatal(err)
		}
	}
	for i, g := range gs {
		g.pool = core.PoolID(1 + i%pools)
	}
	r.ctl.gplant = pl
	var now core.Tick
	step1 := func(leased bool) {
		r.now, r.raw = now, now
		in.Now, in.Raw, in.Leased = now, now, leased
		r.settle(&in)
		r.heal(true)
		for j := 1; j < pools && j < len(r.ctl.table.Pools); j++ {
			r.healPool(j)
		}
	}
	step1(true)
	for len(r.ctl.table.Pools) < pools && r.settle(&in) {
	}
	// on is the disks holding a member of each pool, all those of any.
	on := make([][]int, pools)
	var all []int
	for p := range on {
		j, _ := r.ctl.tablePool(core.PoolID(p + 1))
		for _, e := range r.ctl.table.Pools[j].PGs {
			if i := int(e.Members[0].Disk) - 1; !slices.Contains(on[p], i) {
				on[p] = append(on[p], i)
				if !slices.Contains(all, i) {
					all = append(all, i)
				}
			}
		}
	}
	hot := all[0]
	pick := func(p core.PoolID) *grantDisk {
		if rng.IntN(4) != 0 && slices.Contains(on[p-1], hot) {
			return &ds[hot]
		}
		return &ds[on[p-1][rng.IntN(len(on[p-1]))]]
	}

	var leaseFrom core.Tick
	var old *Control
	oldNode, oldTo := -1, core.Tick(0)
	var held [5]uint64
	var refused, capErr error
	deaths := 0
	kills := rand.New(rand.NewPCG(sim.Salted(seed), 637))
	killAt := core.Tick(0)
	nets := rand.New(rand.NewPCG(sim.Salted(seed), 752))
	const lateBy = 5 * sec
	// post puts m on its way, in a late run one in four late and one in eight a second time.
	post := func(msgs []grantMsg, m grantMsg) []grantMsg {
		if !late || now >= faultsEnd {
			return append(msgs, m)
		}
		at := m.at
		if nets.IntN(4) == 0 {
			m.at = at + core.Tick(nets.IntN(int(lateBy/step)))*step
		}
		msgs = append(msgs, m)
		if nets.IntN(8) == 0 {
			m.at = at + core.Tick(nets.IntN(int(lateBy/step)))*step
			m.beat.Pools, m.ans.Grants = slices.Clone(m.beat.Pools), slices.Clone(m.ans.Grants)
			msgs = append(msgs, m)
		}
		return msgs
	}
	// quiet is a daemon's pause in a late run, each of its spells 3 s.
	quiet := func(i int) bool { return late && now < faultsEnd && (int(now/(3*sec))+i)%2 == 0 }

	var inv sim.Invariants
	inv.Register(invGrantFlush, func() error { return refused })
	inv.Register(invGrantRoom, func() error {
		for _, i := range all {
			var sum uint64
			for _, g := range gs {
				if !g.fenced && slices.Contains(on[g.pool-1], i) && slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == g.id }) {
					sum += g.landable()
				}
			}
			if d := &ds[i]; max(d.live, d.limit)+sum > d.blocks-d.reserve {
				return fmt.Errorf("disk %d at %d of %d, limit %d, reserve %d: daemons can land %d at %v", i+1, d.live, d.blocks, d.limit, d.reserve, sum, now)
			}
		}
		return nil
	})
	inv.Register(invGrantHeld, func() error {
		for i, g := range gs {
			held, buffered, _ := g.gc.Granted(g.pool)
			var err error
			r.ctl.each(g.pool, func(s *SessionEntry, e *grantEntry) {
				if n := r.ctl.countOf(s, e); s.ID == g.id && !g.fenced && n < max(held, buffered) {
					err = fmt.Errorf("daemon %d holds %d with %d buffered, counted at %d at %v", i, held, buffered, n, now)
				}
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	inv.Register(invGrantCap, func() error { return capErr })
	for _, name := range only {
		inv.Only(name)
	}

	var msgs, due []grantMsg
	nextFail := 5*sec + ticks(500)
	waiting := func() int {
		return slices.IndexFunc(gs, func(g *grantDaemon) bool { return !g.dead && !g.fenced && g.served+10*sec < now })
	}
	unheard := func() (n int) {
		for p := range pools {
			m, _ := r.ctl.Unheard(core.PoolID(p + 1))
			n += m
		}
		return n
	}
	for now = step; now < end || now < last && (waiting() >= 0 || unheard() > 0); now += step {
		faults := now < faultsEnd
		r.now, r.raw = now, now
		if old != nil && now >= oldTo {
			old, oldNode = nil, -1
		}
		if faults && now >= nextFail && old == nil && now >= leaseFrom {
			nextFail = now + 3*sec + ticks(800)
			oldTo = now
			if rng.IntN(2) == 0 {
				old, oldNode, oldTo = r.ctl, r.l, now+ticks(300)
			}
			r.failover()
			r.ctl.gplant = pl
			leaseFrom = oldTo + ticks(100)
			for _, g := range gs {
				g.learn = now + ticks(300)
			}
			killAt = leaseFrom + core.Tick(kills.IntN(300))*step
		}
		if faults && deaths < 4 && rng.IntN(deathOdds) == 0 {
			g := gs[rng.IntN(len(gs))]
			g.dead, g.idle = true, rng.IntN(2) == 0
			calls.Forget(uint64(slices.Index(gs, g)))
			deaths++
		}
		if g := gs[kills.IntN(len(gs))]; (now == killAt || faults && kills.IntN(1000) == 0) && !g.dead && !g.fenced {
			g.gc, g.idle = GrantClient{plant: dp}, g.idle || kills.IntN(2) == 0
			g.inc, g.first, g.answered, g.arrived, g.served = g.inc+1, g.req+1, 0, 0, now
		}

		due, msgs = append(due[:0], msgs...), msgs[:0]
		for _, m := range due {
			if m.at > now {
				msgs = append(msgs, m)
				continue
			}
			switch m.kind {
			case grantFill:
				r.event(uint32(m.node), chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: logOf(uint32(m.node)), Fill: m.fill}}}))
			case grantReply:
				g := gs[m.daemon]
				calls.Answer(uint64(m.daemon))
				if g.dead || g.fenced || m.ans.Request < g.first {
					continue
				}
				// As SessionClient.Answer does, also for one the grants take no more.
				g.answered, g.arrived = m.ans.Request, now
				g.fenced = g.gc.Answer(&m.ans) && m.ans.Status == SessionFenced
			case grantBeat:
				a := SessionAnswer{Grants: make([]PoolGrant, 0, 1)}
				ok := false
				switch m.node {
				case r.l:
					ok = r.ctl.Renew(r.at(), now >= leaseFrom, &m.beat, &a)
					if ok && len(a.Grants) > 0 && a.Grants[0].Grant > 0 && capErr == nil {
						capErr = r.ctl.overCap(m.beat.Pools[0].Pool, m.beat.Session, a.Grants[0].Grant, now)
					}
				case oldNode:
					ok = old.Renew(lease.Time{Boot: now, Raw: now}, true, &m.beat, &a)
				}
				if ok && rng.IntN(20) != 0 {
					msgs = post(msgs, grantMsg{at: now + ticks(3), daemon: m.daemon, kind: grantReply, ans: a})
				}
			}
		}

		for i, g := range gs {
			if g.fenced {
				continue
			}
			if grant, _, _ := g.gc.Granted(g.pool); grant > 0 {
				g.served = now
			}
			rate := g.writeRate
			if now >= end {
				rate /= calmly
			}
			if w := rng.Uint64N(rate + 1); !g.idle && !quiet(i) && (int(now/sec)+i)%4 != 0 && !g.gc.Buffer(g.pool, w, now) {
				pick(g.pool).land(w, false)
			}
			if _, buffered, _ := g.gc.Granted(g.pool); buffered > 0 {
				f := min(buffered, g.flushRate)
				g.gc.Flushed(g.pool, f)
				if !slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == g.id }) {
					continue
				}
				if d := pick(g.pool); !d.land(f, true) && refused == nil {
					refused = fmt.Errorf("daemon %d's flush of %d blocks on a disk at %d of %d less %d at %v", i, f, d.live, d.blocks, d.reserve, now)
				}
			}
			if now >= g.learn {
				g.to = r.l
			}
			early := g.gc.Due()
			if now < g.next && !early {
				continue
			}
			if !early {
				g.next = now + sec
			}
			g.req++
			b := SessionBeat{Session: g.id, Incarnation: g.inc, Request: g.req, Sent: now, Answered: g.answered, Arrived: g.arrived}
			g.gc.Beat(&b)
			if len(b.Pools) == 0 || b.Pools[0].Ask == 0 {
				g.served = now
			}
			if !g.dead {
				calls.Open(uint64(i), "heartbeat", now)
			}
			if !g.dead && rng.IntN(20) != 0 {
				msgs = post(msgs, grantMsg{at: now + ticks(3), daemon: i, node: g.to, kind: grantBeat, beat: b})
			}
		}

		if now%(5*sec) == 0 {
			hot = all[rng.IntN(len(all))]
		}
		if now%sec == 0 {
			for i := range ds {
				d := &ds[i]
				if now%(10*sec) == 0 {
					d.target = d.blocks * (60 + rng.Uint64N(41)) / 100
					if !faults {
						d.target = d.blocks * 60 / 100
					}
				}
				if d.live > d.target && rng.IntN(2) == 0 {
					d.live -= rng.Uint64N(d.live - d.target + 1)
				}
				if !faults || rng.IntN(10) != 0 {
					msgs = append(msgs, grantMsg{at: now + ticks(30), node: i, kind: grantFill, fill: d.live})
				}
			}
			for n := range uint32(5) {
				if !faults || rng.IntN(3) == 0 {
					held[n] = r.ctl.SessionTable().Version
				}
				nr := NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n)}}, Sessions: held[n]}
				if int(n) < nd {
					nr.Opened[0].Blocks, nr.Opened[0].Reserve = ds[n].blocks, ds[n].reserve
				}
				r.heartbeat(&nr)
			}
		}
		if now%(sec/10) == 0 {
			step1(now >= leaseFrom)
		}
		if err := inv.Check(); err != nil {
			return fmt.Errorf("seed %d: %w", seed, err)
		}
	}
	if err := calls.Unanswered(now - 10*sec); err != nil {
		return fmt.Errorf("seed %d: %w", seed, err)
	}
	if i := waiting(); i >= 0 {
		return fmt.Errorf("seed %d: daemon %d asks and holds no grant from %v to %v", seed, i, gs[i].served, now)
	}
	for i, g := range gs {
		for _, e := range r.ctl.grants {
			if e.session == g.id && !g.dead && !g.fenced && len(g.gc.pools) == 0 && e.count > 0 {
				return fmt.Errorf("seed %d: the leader counts %d blocks at %v for daemon %d, which holds nothing", seed, e.count, now, i)
			}
		}
	}
	if n := unheard(); n > 0 {
		return fmt.Errorf("seed %d: the leader counts %d mounts as not heard from at %v, %v after the last fault", seed, n, now, now-faultsEnd)
	}
	return nil
}

// No flush under a grant is refused for space, and no reply grants past (1 + k) × (the grants
// counted on a disk) + F ≤ g_d or 2 × (the others' count + grant) + F ≤ available: through failovers
// with the old leader answering a while, lost and delayed heartbeats and fills, daemons cut off
// from the leader streaming under their grants until their fences are acknowledged, and space
// freed, each seed run as it is, tight, tight with two pools sharing the disks, and tight with
// heartbeats and answers late, doubled and out of order.
func TestNoGrantedFlushIsRefusedForSpace(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		for _, run := range []struct {
			tight, late bool
			pools       int
		}{{false, false, 1}, {true, false, 1}, {true, false, 2}, {true, true, 1}} {
			if err := grantsRunCalls(t, seed, run.tight, run.late, run.pools, grantPlants{}, grantClientPlants{}, &sim.Calls{}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Seed 102 of the tight grant run: a reply that renews a node's buffered floor above the room
// left under the cap opens a reuse window of (1 + k) × the floor, and the daemons land past g_d.
func TestAReplyNeverGrantsPastTheCap(t *testing.T) {
	if err := grantsRun(t, 102, true, 1, grantPlants{}, grantClientPlants{}); err != nil {
		t.Fatal(err)
	}
}

// lapseRun has session 0 hold its grant on a disk whose gap is three times the pool's cap, then
// lapse with its fence unacknowledged while sessions 1 and 2 ask, and reports what the three can
// still land past the gap as the grant run's invGrantRoom.
func lapseRun(t *testing.T, pl grantPlants) error {
	r := newGrantRun(t, mib(2560), mib(16), 90, 3, mib(1280))
	r.ctl.gplant = pl
	gs := r.rounds(3, []uint64{mib(80), 0, 0}, make([]uint64, 3))
	for r.tick(sec); !r.fenced(r.sess[0].id); r.tick(sec) {
		for i := 1; i < 3; i++ {
			gs[i] = r.beat(i, PoolBeat{Ask: mib(80), Held: gs[i]})
		}
		r.fills()
	}
	for range 3 {
		for i := 1; i < 3; i++ {
			gs[i] = r.beat(i, PoolBeat{Ask: mib(80), Held: gs[i]})
		}
	}
	if land, gap := (1+ReuseBudget)*sum(gs), r.ctl.poolGrant(1).gap; land > gap {
		return fmt.Errorf("invariant %q: grants %v MiB can land %d blocks over a gap of %d", invGrantRoom, inMiB(gs), land, gap)
	}
	return nil
}

// Each planted counting bug fails an invariant: a lapsed session's grant dropped before its fence
// is acknowledged, which the grant run's disks have too much slack to show, and a new leader
// counting a session at no more than it says it holds, at seed 16 of the tight run (73 of the first 1,000);
// and grants capped and held per pool only, in the tight run with two pools (129 of the first 200).
func TestPlantedGrantBugsOverrun(t *testing.T) {
	if err := lapseRun(t, grantPlants{}); err != nil {
		t.Fatal(err)
	}
	if err := lapseRun(t, grantPlants{dropLapsed: true}); err == nil || !strings.Contains(err.Error(), invGrantRoom) {
		t.Errorf("no lapsed count, lapse while others ask: %v", err)
	}
	grantRoomBreaks(t, 16, seeds.For(19, 300), 1, "no failover count", grantPlants{unheardZero: true}, grantClientPlants{})
	grantRoomBreaks(t, 0, seeds.For(271, 300), 1, "grants capped by half of available only", grantPlants{noGapCap: true}, grantClientPlants{})
	grantRoomBreaks(t, 0, seeds.For(222, 300), 2, "grants capped and held per pool", grantPlants{perPool: true}, grantClientPlants{})
	scan(t, 32, seeds.For(5, 300), "a grant taken for echoed by its value", invGrantHeld, func(seed uint64) error {
		return grantsRunCalls(t, seed, true, true, 1, grantPlants{echoByValue: true}, grantClientPlants{}, &sim.Calls{}, invGrantHeld)
	})
	if g := shrinkRun(t, grantPlants{shrinkAtOnce: true}).Granted(); g != mib(150) {
		t.Errorf("a shrink counted at once counted %v MiB, want the three shrunk grants' 150", inMiB([]uint64{g}))
	}
}

// grantRoomBreaks fails t unless the tight grant run of pools with bug planted breaks invGrantRoom at one of n seeds from first.
func grantRoomBreaks(t *testing.T, first uint64, n, pools int, bug string, pl grantPlants, dp grantClientPlants) {
	t.Helper()
	scan(t, first, n, bug, invGrantRoom, func(seed uint64) error { return grantsRun(t, seed, true, pools, pl, dp, invGrantRoom) })
}

// A grant reused for the whole session lease lets a daemon land past what the leader counts in the tight run. The other
// daemon-side grant bugs, which its seeds seldom or never show, are planted in TestFlushesBeforeAnAnswerArrivesCountInItsWindow,
// TestAGrantBelowWhatIsBufferedIsNotRaisedToIt and TestAHeartbeatReportsItsFlushesCumulatively.
func TestPlantedDaemonGrantBugsOverrun(t *testing.T) {
	grantRoomBreaks(t, 0, seeds.For(23, 300), 1, "a grant reused for the whole lease", grantPlants{}, grantClientPlants{wholeLease: true})
}

func TestADroppedAnswerFailsTheGrantsRun(t *testing.T) {
	scan(t, 0, seeds.For(248, 300), "an answer dropped", "unanswered", func(seed uint64) error {
		return grantsRunCalls(t, seed, false, false, 1, grantPlants{}, grantClientPlants{}, &sim.Calls{Drop: 1})
	})
}
