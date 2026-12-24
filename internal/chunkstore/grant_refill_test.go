package chunkstore

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invGrantedLands = "no granted flush is refused or held, nor a disk filled past its room"

// grantSpan is the blocks of each fill write and granted flush: with its record header, three fill
// a 64-block segment past its header, as a chunk's 60 blocks do in one recovery record.
const grantSpan = 20

// grantRoom is P20's cluster on the real control plane: four disks, each filled to a given share of
// its size with a rep3 pool's four PGs under a write_limit, and a daemon's session holding the grant the leader sized
// to the disks' room. Each log has 408 segments of 64 blocks beside its reserve and superblock, and
// its disk reports the size and reserve its node would. Those logs hold more than their room under these
// writes, which overwrite nothing, so a disk filled past its room counts as a refused flush would.
type grantRoom struct {
	a     *authority
	c     *rcluster
	r     *soleRun
	lim   *limitRun
	g     uint64
	room  uint64
	data  []byte
	t     *testing.T
	stuck bool
}

// newGrantRoom builds the cluster on seed's scheduler, plant changing it before its nodes start,
// fills its fullest disk to permille thousandths of its size under a write_limit of limit
// percent, and takes the grant.
func newGrantRoom(t *testing.T, seed, permille uint64, limit uint8, plant func(*authority, *rcluster)) *grantRoom {
	const segs, reserve = 408, 24
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1 + reserve + segs}
	logCfg := func(cfg *Config) { cfg.Log.NoReserve, cfg.Log.Reserve = false, reserve }
	cfg := testConfig()
	logCfg(&cfg)
	room, ok := disklog.Room(cfg.Log, geo, movedEntryBytes)
	if !ok {
		t.Fatal("the log's settings are refused")
	}
	a := &authority{pool: Pool{Replicas: 3, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: limit, PGCount: 4},
		down: map[uint32]core.Tick{}, drain: map[uint32]bool{}, opened: map[uint32][]OpenedLog{}}
	a.size = OpenedLog{Blocks: geo.DiskBlocks(), Reserve: geo.DiskBlocks() - room}
	tbl := realControl(t, a, 4)
	set := sim.DefaultSettings()
	set.SlewClocks()
	c := newRClusterOnDisks(t, tbl, sim.New(seed, set), logCfg, geo)
	if plant != nil {
		plant(a, c)
	}
	a.attach(c)
	x := &grantRoom{a: a, c: c, room: room, r: &soleRun{c: c, a: a, isolated: map[uint32]bool{}, acked: map[core.ChunkID]uint64{}}, data: bytes.Repeat([]byte{1}, grantSpan*core.BlockSize), t: t}
	x.lim = &limitRun{c: c, pct: uint64(limit), reserve: a.size.Reserve, blocks: make([]uint64, len(c.reps)), boots: make([]int, len(c.reps)),
		seen: map[[3]uint64]bool{}, past: map[[3]uint64]bool{}, over: map[verKey]bool{}, live: make([]uint64, len(c.reps)), mapped: make([][]uint64, len(c.reps))}
	for n := range c.reps {
		x.lim.blocks[n] = a.size.Blocks
	}
	for n := range c.reps {
		x.lim.setLimits(n)
	}
	k := uint32(0)
	for ; x.most() < a.size.Blocks*permille/1000; k++ {
		pg := core.PGID{Pool: testPool, Index: k % 4}
		ch := chunkIn(pg, 4, k/4)
		for b := range uint32(3) {
			if id := c.write(pg, ch, b*grantSpan*core.BlockSize, x.data); c.status(id) != StatusOK {
				t.Fatalf("filling write %d answered %v at %d blocks", k, c.reply(id).Status, x.most())
			}
		}
	}
	for i := range uint32(flushChunks + 16) {
		x.lim.chunks = append(x.lim.chunks, chunkIn(core.PGID{Pool: testPool, Index: i % 4}, 4, k/4+1+i/4))
	}
	for n := range c.reps {
		x.lim.mapped[n] = make([]uint64, len(x.lim.chunks))
	}
	x.r.tick(3_000_000)
	// The leader grants nothing until each disk's heartbeat told it what the disk holds now, one of a second.
	for i := 0; x.renew(1<<20) == 0 && i < 3; i++ {
		x.r.tick(1_000_000)
	}
	if x.g = x.renew(1<<20) / grantSpan * grantSpan; x.g == 0 || (1+ReuseBudget)*x.g > flushChunks*60 {
		t.Fatalf("granted %d blocks with the disks at %d of %d", x.g, x.most(), a.size.Blocks)
	}
	return x
}

// most is the most live blocks a disk not lost holds.
func (x *grantRoom) most() uint64 {
	var m uint64
	for n := range x.c.reps {
		if !x.r.isolated[x.c.ids[n]] {
			m = max(m, x.c.reps[n].Store().Log().LiveBlocks())
		}
	}
	return m
}

// renew sends the session's heartbeat asking for ask, holding x.g and as much buffered, and notes
// whether the pool is Stuck. The replicas learn the grants outstanding from the leader's answers to
// their nodes' reports.
func (x *grantRoom) renew(ask uint64) uint64 {
	now, raw := x.a.now()
	g, ok := x.a.cp.Renew(now, raw, testPool, ask, x.g, x.g, 0)
	if !ok {
		x.t.Fatalf("the session heartbeat at %d s went unanswered", x.c.s.Time()/1_000_000)
	}
	cond, ok := x.a.cp.Conditions(testPool)
	x.stuck = x.stuck || ok && len(cond.Stuck) > 0
	return g
}

// flushChunks is how many of the run's chunks take granted flushes, each new blocks, before the
// 16 that take plain writes.
const flushChunks = 48

// flushTo is where granted flush j goes: its chunk and block.
func flushTo(j uint64) (int, uint32) { return int(j % flushChunks), uint32(j/flushChunks) * grantSpan }

// lands sends granted flush j and reports whether it landed within 2 s, leaving every disk within its room.
func (x *grantRoom) lands(j uint64) bool {
	ci, b := flushTo(j)
	rp, ok := x.r.answered(x.flush(ci, b, true), 2_000_000)
	return ok && rp.Status == StatusOK && x.most() <= x.room
}

// flush sends a write of grantSpan blocks at block b of chunk i of the run's chunks, a flush under
// the grant if granted.
func (x *grantRoom) flush(i int, b uint32, granted bool) core.RequestID {
	ch := x.lim.chunks[i]
	pg := core.PGID{Pool: testPool, Index: uint32(i) % 4}
	return x.c.update(x.c.pgFields(pg), ch, b*core.BlockSize, x.data, 0, func(u *Update) { u.Granted = granted })
}

// P20 on the real control plane: a disk is lost and its PGs refill onto the other three, past
// write_limit as recovery may, until each target would no longer hold its log reserve plus (1 + k)
// × the grants outstanding; the copying stops there and the leader raises Stuck. Every flush the
// grant covers, its k reuses included, then lands.
func TestARefillLeavesTheRoomOfTheGrantsOut(t *testing.T) {
	t.Parallel()
	for _, refill := range []bool{false, true} {
		if landed, flushes, stuck := grantRefill(t, refill, nil); landed != flushes || refill && !stuck {
			t.Fatalf("refill %v: %d of %d granted flushes landed, Stuck %v", refill, landed, flushes, stuck)
		}
	}
}

// The grants' room needs both the replicas' stop and the leader's view of the log reserve.
func TestARefillPlantedPastTheGrantsTakesTheirRoom(t *testing.T) {
	t.Parallel()
	for _, name := range slices.Sorted(maps.Keys(grantPlants)) {
		plant := grantPlants[name]
		if landed, flushes, _ := grantRefill(t, true, plant); landed == flushes {
			t.Errorf("%s: every one of %d granted flushes landed", name, flushes)
		}
	}
}

var grantPlants = map[string]func(*authority, *rcluster){
	"copy past the grants": func(a *authority, c *rcluster) { plantAll(c, func(p *replicaPlants) { p.copyPastGrants = true }) },
	"reserve reported 0":   func(a *authority, c *rcluster) { a.size.Reserve = 0 },
}

// grantRefill loses disk 4 if refill and waits out its PGs' recovery and Stuck, then flushes
// (1 + k) × the grant, one after another. The disks start 28.6% full, which the leader grants 740
// blocks against, so that k × the grant exceeds the slack a whole chunk's budget per copy leaves. It returns how many flushes landed, each within 2 s and its disk's room,
// before the first that did not, how many the grant covers, and whether the pool went Stuck.
func grantRefill(t *testing.T, refill bool, plant func(*authority, *rcluster)) (uint64, uint64, bool) {
	x := newGrantRoom(t, 1, 286, 34, plant)
	lost := uint32(4)
	if refill {
		x.r.lose(lost)
	}
	for i := 0; refill && x.r.lost(lost) != nil; i++ {
		if i == 30 {
			t.Fatalf("disk %d never declared lost", lost)
		}
		x.r.tick(1_000_000)
		x.renew(x.g)
	}
	for at := x.c.s.Time(); refill && !x.stuck && x.c.s.Time()-at < StuckAfter+30_000_000; {
		x.r.tick(1_000_000)
		x.renew(x.g)
	}
	flushes := (1 + ReuseBudget) * x.g / grantSpan
	for i := range flushes {
		if !x.lands(i) {
			return i, flushes, x.stuck
		}
	}
	return flushes, flushes, x.stuck
}

// runGrantRoom is P20 seeded: plain writes and granted flushes to the run's chunks, a random disk
// lost and declared lost, and more granted flushes while its PGs refill, (1 + k) × the grant in
// all, then Stuck awaited. It fails t on a broken invariant registered with the simulator; with an
// invariant to plant against, plant changes the cluster and the run checks that invariant alone,
// returning its first violation.
func runGrantRoom(t *testing.T, seed uint64, plant func(*authority, *rcluster), only string) error {
	x := newGrantRoom(t, seed, 326, 33, plant)
	c := x.c
	var held error
	c.inv.Register(invWriteLimit, func() error { return x.lim.err })
	c.inv.Register(invGrantedLands, func() error { return held })
	if only != "" {
		c.planted = true
		c.inv.Only(only)
	}
	c.onEvent = x.lim.onEvent
	rng := core.NewRand(seed ^ 0x6a7a)
	type flushAt struct {
		id core.RequestID
		at core.Tick
		i  int
		b  uint32
	}
	var sent []flushAt
	budget, j := (1+ReuseBudget)*x.g/grantSpan, uint64(0)
	early := budget / 2
	send := func(plain bool) {
		if plain {
			x.flush(flushChunks+int(rng.Below(16)), uint32(rng.Below(60-grantSpan+1)), false)
			return
		}
		i, b := flushTo(j)
		sent = append(sent, flushAt{x.flush(i, b, true), c.s.Time(), i, b})
		budget, j = budget-1, j+1
	}
	check := func() {
		for k := range sent {
			if rp, ok := c.cl.replies[sent[k].id]; ok && rp.Status == StatusRefused {
				sent[k].id, sent[k].at = x.flush(sent[k].i, sent[k].b, true), c.s.Time()
			}
		}
		sent = slices.DeleteFunc(sent, func(f flushAt) bool {
			rp, ok := c.cl.replies[f.id]
			switch {
			case ok && rp.Status != StatusOK && held == nil:
				held = fmt.Errorf("a granted flush answered %v at %d ms", rp.Status, c.s.Time()/1000)
			case !ok && c.s.Time()-f.at >= 2_000_000 && held == nil:
				held = fmt.Errorf("a granted flush unanswered for 2 s at %d ms", c.s.Time()/1000)
			}
			return ok || held != nil
		})
		if most := x.most(); most > x.room && held == nil {
			held = fmt.Errorf("a disk holds %d live blocks past its room of %d at %d ms", most, x.room, c.s.Time()/1000)
		}
	}
	run := func(d core.Tick, each func()) error {
		for end := c.s.Time() + d; c.s.Time() < end; {
			c.runFor(100_000)
			if c.s.Time()%1_000_000 < 100_000 {
				x.r.publish()
				x.renew(x.g)
			}
			each()
			check()
			if c.found != nil {
				return c.found
			}
		}
		return nil
	}
	quiet := func() {}
	if err := run(core.Tick(2_000_000+rng.Below(3_000_000)), func() {
		if rng.Below(2) == 0 {
			send(true)
		}
		if j < early && rng.Below(4) == 0 {
			send(false)
		}
	}); err != nil {
		return err
	}
	if err := run(2_000_000, quiet); err != nil {
		return err
	}
	lost := 1 + uint32(rng.Below(4))
	x.r.lose(lost)
	for i := 0; x.r.lost(lost) != nil; i++ {
		if i == 30 {
			t.Fatalf("seed %d: disk %d never declared lost", seed, lost)
		}
		if err := run(1_000_000, quiet); err != nil {
			return err
		}
	}
	if err := run(1_000_000, quiet); err != nil {
		return err
	}
	if err := run(10_000_000, func() {
		if j < early && rng.Below(3) == 0 {
			send(false)
		}
	}); err != nil {
		return err
	}
	for at := c.s.Time(); !x.stuck && c.s.Time()-at < StuckAfter+20_000_000; {
		if err := run(1_000_000, quiet); err != nil {
			return err
		}
	}
	for budget > 0 {
		for budget > 0 && len(sent) < 8 {
			send(false)
		}
		if err := run(100_000, quiet); err != nil {
			return err
		}
	}
	if err := run(5_000_000, quiet); err != nil {
		return err
	}
	if only == "" && !x.stuck {
		t.Fatalf("seed %d: the refill after disk %d was lost never went Stuck, %d live blocks at most", seed, lost, x.most())
	}
	return c.inv.Check()
}

// P20 seeded: a refill never takes the room of the grants outstanding, so no granted flush is
// refused or held, and a plain write is never admitted onto a disk whose fill with its share of the
// grants has reached write_limit.
func TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runGrantRoom(t, seed, nil, ""); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Each plant breaks its invariant at seed 0: copying into the grants' room or a reserve reported as
// 0 holds a granted flush, and an admission that leaves out the grants passes write_limit.
func TestPlantedGrantRoomBugsBreakTheRefillRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, name := range slices.Sorted(maps.Keys(grantPlants)) {
		plant := grantPlants[name]
		n := map[string]int{"copy past the grants": seeds.For(97, 99), "reserve reported 0": seeds.For(61, 99)}[name]
		if !seeds.Catch(t, &budget, 0, n, func(seed uint64) (bool, error) {
			return breaks(runGrantRoom(t, seed, plant, invGrantedLands), invGrantedLands)
		}) {
			t.Errorf("%s: no seed of %d from 0 broke %q", name, n, invGrantedLands)
		}
	}
	uncounted := func(a *authority, c *rcluster) { plantAll(c, func(p *replicaPlants) { p.grantsUncounted = true }) }
	if n := seeds.For(85, 99); !seeds.Catch(t, &budget, 0, n, func(seed uint64) (bool, error) {
		return breaks(runGrantRoom(t, seed, uncounted, invWriteLimit), invWriteLimit)
	}) {
		t.Errorf("grants uncounted: no seed of %d from 0 broke %q", n, invWriteLimit)
	}
}

// P20 under a 37% write_limit, whose gap below the room is small against a chunk, with the daemon
// still asking for its grant while disk 4's refill runs, echoing what it holds and keeping that
// buffered: as the refill's target nears write_limit the pool's grants fall, to 0 once it passes
// it, and the refill completes past write_limit. Were the cap to leave no chunk for the next copy,
// the copies would stop short of write_limit with the grants still out.
func TestARefillNearingWriteLimitTakesTheGrantsToZeroAndCompletes(t *testing.T) {
	x := newGrantRoom(t, 1, 286, 37, nil)
	lost := uint32(4)
	x.r.lose(lost)
	for i := 0; x.r.lost(lost) != nil; i++ {
		if i == 30 {
			t.Fatalf("disk %d never declared lost", lost)
		}
		x.r.tick(1_000_000)
		x.renew(x.g)
	}
	recovered := func() bool {
		tbl, _ := x.a.cp.Table()
		return !slices.ContainsFunc(tbl.Pools[0].PGs, func(e PGEntry) bool { return !e.Recovered })
	}
	limit := x.a.size.Blocks * uint64(x.a.pool.WriteLimit) / 100
	held, past := x.g, 0
	for i := 0; !recovered(); i++ {
		if i == 300 {
			t.Fatalf("the refill did not complete in 300 s, %d live blocks at most, the daemon holding %d", x.most(), held)
		}
		if x.most() > limit {
			past++
		}
		now, raw := x.a.now()
		var ok bool
		if held, ok = x.a.cp.Renew(now, raw, testPool, x.g, held, held, 0); !ok {
			t.Fatalf("the session heartbeat at %d s went unanswered", x.c.s.Time()/1_000_000)
		}
		// The leader's fill of the target trails it by a heartbeat.
		if held != 0 && past > 2 {
			t.Fatalf("granted %d blocks %d s after a disk passed write_limit's %d, at %d live blocks", held, past, limit, x.most())
		}
		x.r.tick(1_000_000)
	}
	if most := x.most(); held != 0 || most <= limit {
		t.Fatalf("the refill completed at %d live blocks at most, write_limit at %d, the daemon holding %d", most, limit, held)
	}
}

// P20 with a second pool on the same four disks, its PGs placed as the first's, and the session
// asking in both while disk 4's PGs refill. Each disk's store serves both pools, so the refill
// completes past write_limit while both still ask, with no chunk of one pool recovered in the other.
func TestARefillOnADiskTwoPoolsShareCompletesWhileBothAsk(t *testing.T) {
	const other = testPool + 1
	x := newGrantRoom(t, 1, 286, 37, func(a *authority, c *rcluster) {
		p := a.pool
		spec := PoolSpec{Replicas: &p.Replicas, MinLive: &p.MinLive, FailureDomain: p.FailureDomain, MaxPerDomain: &p.MaxPerDomain,
			Locality: p.Locality, Overcommit: &p.Overcommit, WriteLimit: &p.WriteLimit, PGCount: &p.PGCount}
		if err := a.cp.SetPool(other, spec); err != nil {
			t.Fatal(err)
		}
		a.cp.Commit(0, 0)
	})
	held := [2]uint64{x.g / 2, 0}
	renew := func() {
		now, raw := x.a.now()
		for i, pool := range []core.PoolID{testPool, other} {
			var ok bool
			if held[i], ok = x.a.cp.Renew(now, raw, pool, x.g/(2-uint64(i)), held[i], held[i], 0); !ok {
				t.Fatalf("the session heartbeat at %d s went unanswered", x.c.s.Time()/1_000_000)
			}
		}
	}
	renew()
	renew()
	if held[0] == 0 || held[1] == 0 {
		t.Fatalf("the pools granted %v blocks of %d and %d asked", held, x.g/2, x.g)
	}
	lost := uint32(4)
	x.r.lose(lost)
	for i := 0; x.r.lost(lost) != nil; i++ {
		if i == 30 {
			t.Fatalf("disk %d never declared lost", lost)
		}
		x.r.tick(1_000_000)
		renew()
	}
	recovered := func() bool {
		tbl, _ := x.a.cp.Table()
		return !slices.ContainsFunc(tbl.Pools, func(p PoolTable) bool { return !p.Recovered() })
	}
	for i := 0; !recovered(); i++ {
		if i == 300 {
			t.Fatalf("the refill did not complete in 300 s, %d live blocks at most, the session holding %v", x.most(), held)
		}
		renew()
		x.r.tick(1_000_000)
	}
	if limit := x.a.size.Blocks * uint64(x.a.pool.WriteLimit) / 100; x.most() <= limit {
		t.Fatalf("the refill completed at %d live blocks at most, write_limit at %d", x.most(), limit)
	}
}
