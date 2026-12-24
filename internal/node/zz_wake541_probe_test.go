package node

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

func envInt(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

type purgeStand struct {
	stand          int
	stop           clock.Stop
	hold           bool
	late           bool
	unsaid         bool
	off            int64
	away           int64
	restarts       bool
	twice, ctlDies bool
	lag            int64
	early          int64
	ordered        *int
	// absent is how many of the nodes that stop come back 20 heartbeats after the rest.
	absent int
}

func purgeStanding(t *testing.T, seed uint64, c purgeStand) (freed []core.ChunkID, had int, err error) {
	r := newPurgeRun(t, seed, purgePlants{})
	r.files = 48
	if err := r.prepare(); err != nil {
		return nil, 0, err
	}
	kvs := r.export()
	if c.twice {
		for _, sr := range r.ns {
			r.s.CrashFor(sr.id, 50*Interval)
		}
		if err := r.restoredFrom(kvs, r.s.Time()+50*Interval); err != nil {
			return nil, 0, fmt.Errorf("first restore: %w", err)
		}
		r.until(10*Interval, func() bool { return false })
	}
	lead, _ := r.leader()
	if lead == nil {
		return nil, 0, fmt.Errorf("no leader")
	}
	still := []*storeRep{lead.sr}
	for _, sr := range r.ns {
		if sr != lead.sr {
			still = append(still, sr)
		}
	}
	still = still[:c.stand]
	stood := func(sr *storeRep) bool { return slices.Contains(still, sr) }
	sent := 0
	r.hold = func(dm *devMachine, a *core.Action) bool {
		var u chunkstore.Update
		if k, err := chunkstore.Peek(a.Msg.Inline()); err != nil || k != chunkstore.KindPunch || chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) != nil {
			return false
		}
		sent++
		return c.hold
	}
	for i := range r.files {
		if err := r.change(i); err != nil {
			return nil, 0, err
		}
	}
	if !r.until(settleWithin, func() bool { return sent > 0 }) {
		return nil, 0, fmt.Errorf("no punch")
	}
	r.until(core.Tick(r.rng.Below(uint64(max(c.early, 1000)))), func() bool { return false })
	away := core.Tick(c.away) * Interval
	stands := core.Tick(int64(away) + c.off)
	for _, sr := range still {
		r.s.Pause(sr.id, c.stop, stands, false)
		if c.lag > 0 {
			for i := range r.vs {
				v := uint32(i) + firstVoter
				r.s.Partition(sr.id, v, false)
				r.cuts = append(r.cuts, cut{sr.id, v, r.s.Time() + stands + core.Tick(c.lag)})
			}
		}
	}
	h := slices.DeleteFunc(r.kept(), func(id core.ChunkID) bool {
		return !slices.ContainsFunc(r.ns, func(sr *storeRep) bool {
			return !stood(sr) && slices.ContainsFunc(sr.dms, func(dm *devMachine) bool {
				return dm.dl.D != nil && dm.dl.D.Replica() != nil && member(dm.dl.D.Replica(), 1, id)
			})
		})
	})
	gone := []uint32{}
	for _, sr := range r.ns {
		if !stood(sr) {
			gone = append(gone, sr.id)
		}
	}
	for i := len(gone) - 1; i > 0 && c.absent > 0; i-- {
		j := r.rng.Below(uint64(i + 1))
		gone[i], gone[j] = gone[j], gone[i]
	}
	for i, id := range gone {
		if i < c.absent {
			r.s.CrashFor(id, away+20*Interval)
		} else {
			r.s.CrashFor(id, away)
		}
	}
	r.hold = nil
	wake := r.s.Time() + stands
	was := map[*devMachine]map[core.ChunkID]uint64{}
	newest := func() {
		for _, sr := range still {
			for _, dm := range sr.dms {
				if dm.dl.D == nil || dm.dl.D.Store() == nil {
					continue
				}
				m := map[core.ChunkID]uint64{}
				for _, id := range h {
					m[id] = dm.dl.D.Store().Newest(1, id)
				}
				if o := was[dm]; o != nil {
					for id, v := range m {
						if v > o[id] {
							*c.ordered++
						}
					}
				}
				was[dm] = m
			}
		}
	}
	if c.ordered != nil {
		newest()
		at := []core.Tick{wake + core.Tick(max(c.lag, int64(Interval)/2))}
		step := r.begin
		last := ""
		r.begin = func(dm *devMachine) {
			step(dm)
			if os.Getenv("ZTRACE") != "" && r.s.Time() > wake-100_000 {
				traceChunk(t, r, core.ChunkID{Volume: 1, Inode: core.InodeID(envInt("ZTRACE", 2)), Index: uint32(envInt("ZINDEX", 0))}, wake, &last)
			}
			if os.Getenv("ZDBG") != "" && stood(dm.sr) && r.s.Time() > wake && r.s.Time() < wake+core.Tick(c.lag) {
				_, a := r.leader()
				_ = a
				for _, a := range dm.dl.D.metas {
					if a != nil {
						t.Logf("t+%d dev %x epoch %d sess %d raft leader %v lease %v clients %d", r.s.Time()-wake, dm.dl.Cfg.Device, dm.dl.D.epoch, dm.dl.D.held, a.Shard().Raft().Leader() == a.ReplicaID(), func() bool { c := core.Context{Now: r.s.Time()}; _ = c; return false }(), len(dm.dl.D.ph.clients))
					}
				}
			}
			if len(at) > 0 && r.s.Time() >= at[0] {
				at = nil
				newest()
			}
		}
	}
	back := r.s.Time() + max(away, stands)
	r.take = func(dm *devMachine, o *Output) {
		if c.late && stood(dm.sr) && r.s.Time() < back+10*Interval {
			o.Member = false
		}
		if c.unsaid {
			for i := range o.Hands {
				o.Hands[i].Table.Purgers = 0
			}
		}
	}
	if c.ctlDies {
		old := r.group
		ok := false
		r.until(60*Interval, func() bool {
			r.onCtl(func(_ *core.Context, c *meta.Control) { _, err := c.RestoreGroups(0); ok = err == nil })
			return ok
		})
		if !ok {
			return nil, len(h), fmt.Errorf("restore refused")
		}
		r.until(core.Tick(r.rng.Below(20_000)), func() bool { return false })
		if l := r.nodesRun.leader(); l >= 0 {
			r.s.CrashFor(uint32(l)+firstVoter, 3*Interval)
		}
		r.until(settleWithin, func() bool {
			r.onCtl(func(_ *core.Context, c *meta.Control) { r.group = c.ShardMap().Groups[1].ID })
			return r.group > old
		})
		if r.group > old {
			if now := r.s.Time(); now < back+Interval {
				r.until(back+Interval-now, func() bool { return false })
			}
			if err := r.load(kvs); err != nil {
				return nil, len(h), err
			}
		} else if err := r.restoredFrom(kvs, back); err != nil {
			return nil, len(h), err
		}
	} else if err := r.restoredFrom(kvs, back); err != nil {
		return nil, len(h), err
	}
	if os.Getenv("ZSAY") != "" {
		t.Logf("wake %d, back %d, now %d", wake, back, r.s.Time())
	}
	if c.restarts {
		for _, sr := range r.ns {
			if !stood(sr) {
				r.s.CrashFor(sr.id, 2*Interval)
				r.until(core.Tick(r.rng.Below(uint64(5*Interval))), func() bool { return false })
			}
		}
	}
	r.until(25*Interval, func() bool { return false })
	now := r.keptAny()
	return slices.DeleteFunc(slices.Clone(h), func(id core.ChunkID) bool { return slices.Contains(now, id) }), len(h), r.inv.Check()
}

func TestZZPurgeStanding(t *testing.T) {
	first, n := envInt("ZFIRST", 0), envInt("ZN", 3)
	bad, runs, chunks := 0, 0, 0
	for seed := first; seed < first+n; seed++ {
		g := core.NewRand(uint64(seed) * 7919)
		c := purgeStand{stand: 1 + int(g.Below(2)), stop: []clock.Stop{clock.PauseFrozen, clock.PauseFrozen, clock.PauseCounted, clock.Suspend}[g.Below(4)], hold: g.Below(3) == 0, late: g.Below(2) == 0,
			away: int64(50 + g.Below(20)), off: (int64(g.Below(uint64(24*Interval))) - int64(12*Interval)) / 1, restarts: g.Below(3) == 0, twice: os.Getenv("ZMORE") != "" && g.Below(2) == 0, ctlDies: os.Getenv("ZMORE") != "" && g.Below(2) == 0, unsaid: os.Getenv("ZUNSAID") != ""}
		func() {
			freed, had, err := purgeStanding(t, uint64(seed), c)
			runs++
			chunks += had
			if err != nil || len(freed) > 0 {
				bad++
				t.Logf("BAD seed %d %+v: had %d freed %d %v err %v", seed, c, had, len(freed), freed, err)
			}
		}()
	}
	t.Logf("%d runs, %d chunks held, %d bad", runs, chunks, bad)
}

func TestZZSweepStanding(t *testing.T) {
	first, n := envInt("ZFIRST", 0), envInt("ZN", 3)
	bad, skipped := 0, 0
	for seed := first; seed < first+n; seed++ {
		g := core.NewRand(uint64(seed) * 104729)
		stand, cut, off := 1+int(g.Below(2)), g.Below(2) == 0, int64(g.Below(uint64(24*Interval)))-int64(12*Interval)
		if err := func() (err error) {
			defer func() {
				if x := recover(); x != nil {
					skipped++
				}
			}()
			return standing(t, uint64(seed), stand, cut, off)
		}(); err != nil {
			bad++
			t.Logf("BAD seed %d stand %d cut %v off %d: %v", seed, stand, cut, off, err)
		}
	}
	t.Logf("%d runs, %d bad, %d with no leader at the export", n, bad, skipped)
}

func TestZZOldInterval(t *testing.T) {
	first, n := envInt("ZFIRST", 0), envInt("ZN", 3)
	bad, all, some, chunks := 0, 0, 0, 0
	for seed := first; seed < first+n; seed++ {
		g := core.NewRand(uint64(seed) * 15485863)
		ordered := 0
		c := purgeStand{stand: 1 + int(g.Below(2)), stop: clock.PauseFrozen, hold: g.Below(4) == 0, late: g.Below(2) == 0, away: int64(50 + g.Below(20)),
			off: int64(g.Below(uint64(16*Interval))) - int64(8*Interval), lag: int64(g.Below(uint64(6 * Interval))), early: int64(1 + g.Below(40_000)), ordered: &ordered}
		if v := envInt("ZLAG", -1); v >= 0 {
			c.lag = int64(v)
		}
		if v := envInt("ZSTAND", 0); v > 0 {
			c.stand = v
		}
		if v := envInt("ZOFF", 1); v != 1 {
			c.off = int64(v)
		}
		if os.Getenv("ZNOHOLD") != "" {
			c.hold = false
		}
		freed, had, err := purgeStanding(t, uint64(seed), c)
		all += ordered
		chunks += had
		if ordered > 0 {
			some++
		}
		if err != nil || len(freed) > 0 {
			bad++
			t.Logf("BAD seed %d %+v ordered %d: had %d freed %d %v err %v", seed, c, ordered, had, len(freed), freed, err)
		}
	}
	t.Logf("%d runs, %d chunks held, %d bad; %d punches ordered after the wake in %d runs", n, chunks, bad, all, some)
}

func traceChunk(t *testing.T, r *purgeRun, id core.ChunkID, wake core.Tick, last *string) {
	l := r.nodesRun.leader()
	s := ""
	if l >= 0 {
		c := r.vs[l].h.Control()
		pgs := c.Table().Pools[0].PGs
		e := &pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))]
		s = fmt.Sprintf("ctl: epoch %d sess V%d purgers from %d, interval %d members", c.Table().Epoch, c.SessionTable().Version, c.ShardMap().Groups[1].ID, e.Interval)
		for _, m := range e.Members {
			s += fmt.Sprintf(" d%d@n%d:%v", m.Disk, c.Disks()[m.Disk-1].Node, m.Mark)
		}
	}
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if dm.dl.D != nil && dm.dl.D.Store() != nil && dm.dl.D.Replica() != nil {
				st := dm.dl.D.Store()
				if v := st.Newest(1, id); v != 0 {
					s += fmt.Sprintf(" | n%d d%d ep%d sessV%d: newest %x, holds data %v", sr.id, dm.dl.D.Replica().Disk(), dm.dl.D.epoch, st.Sessions().Version, v, len(st.Index().Extents(nil, 1, id, 0)) != 0)
				}
			}
		}
	}
	if s != *last {
		*last = s
		t.Logf("TRACE t=wake%+dms %s", (int64(r.s.Time())-int64(wake))/1000, s)
	}
}

// TestZZOneStands is TestZZOldInterval with one node standing still among ZNODES of one disk each, purger and primary in
// one, and ZABSENT of the nodes that stopped back 20 heartbeats after the others.
func TestZZOneStands(t *testing.T) {
	was := devicesOn
	devicesOn = nil
	for range envInt("ZNODES", 5) {
		devicesOn = append(devicesOn, 1)
	}
	t.Cleanup(func() { devicesOn = was })
	first, n := envInt("ZFIRST", 0), envInt("ZN", 3)
	bad, errs, all, some, chunks := 0, 0, 0, 0, 0
	for seed := first; seed < first+n; seed++ {
		g := core.NewRand(uint64(seed) * 15485863)
		ordered := 0
		c := purgeStand{stand: 1, stop: clock.PauseFrozen, late: g.Below(2) == 0, away: int64(50 + g.Below(20)), absent: envInt("ZABSENT", 1+int(g.Below(2))),
			off: int64(g.Below(uint64(16*Interval))) - int64(8*Interval), early: int64(1 + g.Below(40_000)), ordered: &ordered}
		freed, had, err := purgeStanding(t, uint64(seed), c)
		all += ordered
		chunks += had
		if ordered > 0 {
			some++
		}
		if err != nil {
			errs++
			t.Logf("ERR seed %d: %v", seed, err)
		}
		if len(freed) > 0 {
			bad++
			t.Logf("BAD seed %d %+v ordered %d: had %d freed %d %v err %v", seed, c, ordered, had, len(freed), freed, err)
		}
	}
	t.Logf("%d runs, %d chunks held, %d freed chunks, %d ended in an error; %d punches ordered after the wake in %d runs", n, chunks, bad, errs, all, some)
}

// keptAny is kept, but for a copy a move is still filling, which lists the newest version and holds none of it yet: a chunk
// counts while any copy at the newest version holds data.
func (r *purgeRun) keptAny() []core.ChunkID {
	return slices.DeleteFunc(r.chunks(), func(id core.ChunkID) bool {
		var newest uint64
		live := false
		r.stores(func(d *Device) {
			if v := d.Store().Newest(1, id); member(d.Replica(), 1, id) && v >= newest {
				ch, _ := d.Store().Index().Chunk(1, id)
				live = live && v == newest || ch.Version == v && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0
				newest = v
			}
		})
		return !live
	})
}
