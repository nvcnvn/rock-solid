package chunkstore

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// admitCluster is pg0 led by disk 1 under a pool write_limit of limit, every disk 1,000 blocks; disk 3 (X) reports fill blocks.
func admitCluster(t *testing.T, limit uint8) *rcluster {
	c := newRCluster(t, rtable(4, 2))
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetPool(testPool, Pool{WriteLimit: limit})
		for d := range uint32(3) {
			r.SetDisk(d+1, 1000, 0)
		}
	})
	return c
}

func (c *rcluster) xFills(live uint64) {
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.MemberFill(ctx, 3, live) })
}

func (c *rcluster) status(id core.RequestID) Status {
	c.t.Helper()
	c.settle()
	return c.reply(id).Status
}

func TestWriteLimitAdmission(t *testing.T) {
	t.Parallel()
	c := admitCluster(t, 90)
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 3, 2, 0xaa)
	if live := c.reps[0].disks[2].live; live == 0 || live != c.reps[2].Store().Log().LiveBlocks() {
		t.Fatalf("the primary holds X's fill as %d from its acknowledgment, X counts %d", live, c.reps[2].Store().Log().LiveBlocks())
	}

	c.xFills(910)
	if st := c.status(c.write(pg0, ch, 0, []byte{1})); st != StatusNoSpace {
		t.Fatalf("a write adding live data with X at 91%%: %v", st)
	}
	c.xFills(910)
	if st := c.status(c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, func(u *Update) { u.Granted = true })); st != StatusOK {
		t.Fatalf("a granted flush: %v", st)
	}
	c.xFills(910)
	if st := c.status(c.write(pg0, ch, 3*core.BlockSize+10, make([]byte, core.BlockSize))); st != StatusOK {
		t.Fatalf("an overwrite of blocks 3 and 4, held live: %v", st)
	}
	c.xFills(910)
	if st := c.status(c.write(pg0, ch, 3*core.BlockSize, make([]byte, 3*core.BlockSize))); st != StatusNoSpace {
		t.Fatalf("an overwrite of blocks 3 and 4 with block 5 never written: %v", st)
	}
	c.xFills(910)
	if st := c.status(c.update(c.pgFields(pg0), ch, 3*core.BlockSize, []byte{1}, 0, func(u *Update) { u.Snapshot = 1 })); st != StatusNoSpace {
		t.Fatalf("an overwrite a freeze is due for: %v", st)
	}
	c.xFills(910)
	if st := c.status(c.update(c.pgFields(pg0), ch, 3*core.BlockSize, nil, 100, nil)); st != StatusOK {
		t.Fatalf("a punch: %v", st)
	}

	c.xFills(880)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetGrants(testPool, 0, 0) })
	if st := c.status(c.write(pg0, ch, 6*core.BlockSize, []byte{1})); st != StatusOK {
		t.Fatalf("every member under 90%%: %v", st)
	}
	// rep3 on three disks puts a member of every PG on X, a share of 1: each block granted counts on it.
	c.xFills(880)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetGrants(testPool, 20, 0) })
	if st := c.status(c.write(pg0, ch, 7*core.BlockSize, []byte{1})); st != StatusNoSpace {
		t.Fatalf("X at 88%% with its share of grants reaching 90%%: %v", st)
	}
	c.xFills(880)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetGrants(testPool, 19, 0) })
	if st := c.status(c.write(pg0, ch, 7*core.BlockSize, []byte{1})); st != StatusOK {
		t.Fatalf("X at 88%% with grants short of 90%%: %v", st)
	}
}

// Two pools on one disk at 92% total fill: each checks its own limit against the disk's total fill.
func TestEachPoolChecksItsOwnLimit(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	p2 := tbl.Pools[0]
	p2.ID = testPool + 1
	tbl.Pools = append(tbl.Pools, p2)
	c := newRCluster(t, tbl)
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetPool(testPool, Pool{WriteLimit: 95})
		r.SetPool(testPool+1, Pool{WriteLimit: 90})
		for d := range uint32(3) {
			r.SetDisk(d+1, 1000, 0)
		}
		r.MemberFill(ctx, 3, 920)
	})
	p1 := c.write(pg0, chunkIn(pg0, 4, 0), 0, []byte{1})
	pg := core.PGID{Pool: testPool + 1}
	if st := c.status(c.write(pg, chunkIn(pg, 4, 0), 0, []byte{1})); st != StatusNoSpace {
		t.Fatalf("P2 at 92%% of a 90%% limit: %v", st)
	}
	if st := c.status(p1); st != StatusOK {
		t.Fatalf("P1 at 92%% of a 95%% limit: %v", st)
	}
}

const (
	invWriteLimit = "a disk passes write_limit only through granted flushes, overwrites, punches and recovery"
	invLimitRoom  = "no disk passes write_limit by more than the room it had below it"
)

// limitSpan is the blocks of each chunk the write-limit run writes, and limitRoom the blocks each disk may fill past its fill at the start before it reaches its write_limit.
const (
	limitSpan = 64
	limitRoom = 300
)

type verKey struct {
	chunk   core.ChunkID
	version uint64
}

type blockAt struct {
	chunk core.ChunkID
	block uint32
}

// limitRun is a detector cluster whose disks each reach their pool's write_limit limitRoom blocks above their fill at the start, while a client writes new blocks, overwrites, punches and granted flushes to the chunks of every PG, so that every PG's primary fills each disk at once, and its disk nodes reboot or slow on a path one at a time. A primary decides from the fills its members last reported, so a disk may pass its limit by the plain writes its primaries ordered before they heard: what must never raise a disk past its limit is a plain write ordered while a member's fill its primary held had reached its limit.
type limitRun struct {
	c   *rcluster
	rng *core.Rand
	// blocks and reserve are each disk's size and log reserve as its replicas hold them, and pct the pool's write_limit.
	pct     uint64
	reserve uint64
	blocks  []uint64
	boots   []int
	chunks  []core.ChunkID
	// seen is each version a primary ordered, by node, boot and store request; past those of them that are plain writes ordered while a member's held fill had reached its limit, and over their versions once their stores numbered them.
	seen map[[3]uint64]bool
	past map[[3]uint64]bool
	over map[verKey]bool
	// live is each node's live blocks before its current event and mapped the version its index maps of each chunk.
	live    []uint64
	mapped  [][]uint64
	err     error
	roomErr error
	acked   []blockAt
	noSpace int
}

func (r *limitRun) limit(n int) uint64 { return r.blocks[n] * r.pct / 100 }

func (r *limitRun) setLimits(n int) {
	rep := r.c.reps[n]
	rep.SetPool(testPool, Pool{WriteLimit: uint8(r.pct)})
	for k, b := range r.blocks {
		rep.SetDisk(r.c.ids[k], b, r.reserve)
	}
	r.boots[n] = r.c.boots[n]
}

// heldFull reports whether node n's replica holds a fill at or past its limit for a member of pg,
// the grants outstanding on its pool counted at the member's share.
func (r *limitRun) heldFull(n int, pg core.PGID) bool {
	rep := r.c.reps[n]
	p, e := rep.table.entry(pg)
	if e == nil {
		return false
	}
	var grants uint64
	for _, pi := range rep.pools {
		if pi.id == pg.Pool {
			grants = pi.grants
		}
	}
	for _, m := range e.Members {
		var live uint64
		if int(m.Disk) < len(rep.disks) {
			live = rep.disks[m.Disk].live
		}
		if m.Disk == rep.cfg.Disk {
			live = rep.live
		}
		var slots uint64
		for i := range p.PGs {
			for _, x := range p.PGs[i].Members {
				if x.Disk == m.Disk {
					slots++
				}
			}
		}
		if k := r.c.node(m.Disk); k >= 0 && live+mulDivUp(grants, slots, uint64(len(p.PGs))) >= r.limit(k) {
			return true
		}
	}
	return false
}

// number records the version of each write in past that node n's store has numbered.
func (r *limitRun) number(n int) {
	for i := range r.c.reps[n].vers {
		v := &r.c.reps[n].vers[i]
		if v.ordered && r.past[[3]uint64{uint64(n), uint64(r.c.boots[n]), v.req}] {
			r.over[verKey{v.u.Chunk, v.u.Version}] = true
		}
	}
}

func (r *limitRun) maps(n int, i int) uint64 {
	ix := r.c.reps[n].Store().Index()
	if ix == nil {
		return 0
	}
	ch, _ := ix.Chunk(testPool, r.chunks[i])
	return ch.Version
}

func (r *limitRun) onEvent(n int, ev *core.Event, done bool) {
	rep := r.c.reps[n]
	if r.boots[n] != r.c.boots[n] {
		r.setLimits(n)
	}
	if !rep.Store().Serving() {
		r.live[n] = math.MaxUint64
		return
	}
	if !done {
		r.number(n)
		r.live[n] = rep.Store().Log().LiveBlocks()
		for i := range r.chunks {
			r.mapped[n][i] = r.maps(n, i)
		}
		return
	}
	for i := range rep.vers {
		v := &rep.vers[i]
		key := [3]uint64{uint64(n), uint64(r.c.boots[n]), v.req}
		if r.seen[key] {
			continue
		}
		r.seen[key] = true
		if u := &v.u; u.Kind == KindWrite && !u.Granted && r.heldFull(n, u.PG.PG) && !rep.Store().Overwrites(testPool, u.Chunk, u.Off, u.Len, u.Snapshot) {
			r.past[key] = true
		}
	}
	r.number(n)
	live := rep.Store().Log().LiveBlocks()
	if live > r.limit(n)+limitRoom && r.roomErr == nil {
		r.roomErr = fmt.Errorf("disk %d holds %d live blocks, past its limit of %d by more than %d", r.c.ids[n], live, r.limit(n), limitRoom)
	}
	if live <= r.limit(n) || live <= r.live[n] || r.err != nil {
		return
	}
	for i, ch := range r.chunks {
		if v := r.maps(n, i); v != r.mapped[n][i] && r.over[verKey{ch, v}] {
			r.err = fmt.Errorf("disk %d mapped %#x of %v, a plain write ordered while a member's held fill had reached its limit, at %d live blocks, past its limit of %d", r.c.ids[n], v, ch, live, r.limit(n))
		}
	}
}

// limitClient writes and punches the chunks of every PG with up to 8 requests unanswered: a punch in 10, an overwrite of a block written before in 3, a granted flush of a new block in 10, and otherwise a new block.
type limitClient struct {
	r   *limitRun
	rng *core.Rand
	at  map[core.RequestID]core.Tick
	ops map[core.RequestID]blockAt
}

func (lc *limitClient) Ready() bool {
	c := lc.r.c
	out := 0
	for _, id := range slices.Sorted(maps.Keys(lc.at)) {
		at := lc.at[id]
		rp, done := c.cl.replies[id]
		switch {
		case done && rp.Status == StatusOK:
			if b, ok := lc.ops[id]; ok {
				lc.r.acked = append(lc.r.acked, b)
			}
		case done && rp.Status == StatusNoSpace:
			lc.r.noSpace++
		case !done && c.s.Time()-at < abandonAfter:
			out++
			continue
		}
		delete(lc.at, id)
	}
	return out < 8
}

func (lc *limitClient) Next(ctx *core.Context, acts []core.Action) []core.Action {
	r, c := lc.r, lc.r.c
	b := blockAt{chunk: r.chunks[lc.rng.Below(uint64(len(r.chunks)))], block: uint32(lc.rng.Below(limitSpan))}
	k := lc.rng.Below(10)
	if k >= 1 && k < 4 && len(r.acked) > 0 {
		b = r.acked[lc.rng.Below(uint64(len(r.acked)))]
	}
	pg := core.PGID{Pool: testPool, Index: core.PGIndexOf(b.chunk.Hash(), 4)}
	_, e := c.table.entry(pg)
	lead, ok := e.primary()
	if !ok {
		return acts
	}
	c.nextID++
	id := c.nextID
	lc.at[id] = c.s.Time()
	u := Update{Kind: KindPunch, ID: id, Oldest: sendOnceOldest(id), PG: c.pgFields(pg), Session: 1, Incarnation: 1, Chunk: b.chunk, Off: b.block * core.BlockSize, Len: (1 + uint32(lc.rng.Below(4))) * core.BlockSize}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
	if k != 0 {
		u.Kind, u.Len, u.Granted = KindWrite, core.BlockSize, k == 4
		buf, err := ctx.Pool.AllocZeroed(core.BlockSize)
		if err != nil {
			panic(err)
		}
		ctx.Pool.Bytes(buf)[0] = byte(id)
		a.Msg.Buf = buf
		c.cl.sent[id] = buf
		lc.ops[id] = b
	}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	return append(acts, a)
}

// runLimit runs the write-limit workload for 20 s of faults and 5 s after, failing t on a broken invariant registered with the simulator; with an invariant to plant against, the primaries admit plain writes past the limit and it checks that invariant alone, returning its first violation.
func runLimit(t *testing.T, seed uint64, plant string) error {
	planted := plant != ""
	set := sim.DefaultSettings()
	set.SlewClocks()
	d := newDClusterOn(t, seed, set, true)
	c := d.rcluster
	for _, x := range d.a.rec.Disks() {
		d.faulty[x.ID] = true
	}
	r := &limitRun{c: c, pct: 90, rng: core.NewRand(seed ^ 0x11417), blocks: make([]uint64, len(c.reps)), boots: make([]int, len(c.reps)),
		seen: map[[3]uint64]bool{}, past: map[[3]uint64]bool{}, over: map[verKey]bool{}, live: make([]uint64, len(c.reps)), mapped: make([][]uint64, len(c.reps))}
	for i := range uint32(4) {
		for k := range uint32(4) {
			r.chunks = append(r.chunks, chunkIn(core.PGID{Pool: testPool, Index: i}, 4, k))
		}
	}
	d.a.sizes = map[uint32]OpenedLog{}
	for n := range c.reps {
		r.blocks[n] = (c.reps[n].Store().Log().LiveBlocks()+limitRoom)*100/90 + 1
		r.mapped[n] = make([]uint64, len(r.chunks))
		d.a.sizes[uint32(n)] = OpenedLog{Blocks: r.blocks[n], Reserve: r.reserve}
	}
	// The leader hears the sizes now, as the nodes' next reports would, so that no answer it sends
	// the replicas gives a disk the size the start reported.
	now, _ := d.a.now()
	for n := range c.reps {
		if err := d.a.cp.Heartbeat(now, uint32(n), []OpenedLog{{Log: c.logs[n], Blocks: r.blocks[n], Reserve: r.reserve}}); err != nil {
			t.Fatal(err)
		}
	}
	if planted {
		c.replicaPlants.admitPastLimit = true
		c.planted = true
	}
	for n := range c.reps {
		c.reps[n].plant = c.replicaPlants
		r.setLimits(n)
	}
	c.inv.Register(invWriteLimit, func() error { return r.err })
	c.inv.Register(invLimitRoom, func() error { return r.roomErr })
	x, ended := c.record(), false
	c.inv.Register(invLinearizable, func() error {
		if !ended {
			return nil
		}
		return x.check()
	})
	if planted {
		c.inv.Only(plant)
	}
	c.onEvent = r.onEvent
	c.addClient(&limitClient{r: r, rng: r.rng.Fork(), at: map[core.RequestID]core.Tick{}, ops: map[core.RequestID]blockAt{}})
	faulted, kind, other := -1, uint64(0), uint32(0)
	next, until := c.s.Time()+sec, core.Tick(0)
	end := c.s.Time() + 20*sec
	for c.s.Time() < end+5*sec {
		d.tend()
		switch now := c.s.Time(); {
		case faulted >= 0 && now >= until:
			if kind == 1 {
				c.s.Queue(uint32(faulted), other, 0)
			}
			faulted, next = -1, now+sec+core.Tick(r.rng.Below(uint64(2*sec)))
		case faulted < 0 && now >= next && now < end:
			n := int(r.rng.Below(uint64(len(c.reps))))
			if !c.s.Node(uint32(n)).Up() {
				break
			}
			faulted, kind = n, r.rng.Below(2)
			if kind == 0 {
				c.s.Reboot(uint32(n))
				until = now + sec
			} else {
				other = (uint32(n) + 1 + uint32(r.rng.Below(uint64(len(c.reps)-1)))) % uint32(len(c.reps))
				c.s.Queue(uint32(n), other, 200_000+core.Tick(r.rng.Below(800_000)))
				until = now + 200_000 + core.Tick(r.rng.Below(1_800_000))
			}
		}
		if !c.step() {
			break
		}
		if c.found != nil {
			return c.found
		}
	}
	if !planted && r.noSpace == 0 {
		t.Fatalf("seed %d: no write was refused for space", seed)
	}
	if !planted {
		if err := c.serves(d.tend, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	ended = true
	return c.inv.Check()
}

// A disk passes write_limit only through granted flushes, overwrites, punches and recovery: the primaries of four PGs fill three disks to their limits at once while disk nodes reboot or slow on a path.
func TestWritesPassTheWriteLimitOnlyWhereAdmitted(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 10, func(seed uint64) {
		if err := runLimit(t, seed, ""); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// The planted primary that orders plain writes past a member's write_limit breaks each invariant, checked alone, at seed 0: the versions it orders past the limit, and the room each disk had below it, which correct runs pass by at most limitRoom blocks and the plant by more.
func TestPlantedLimitBugBreaksTheLimitRun(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	for _, inv := range []string{invWriteLimit, invLimitRoom} {
		if n := seeds.For(99, 99); !seeds.Catch(t, &budget, 0, n, func(seed uint64) (bool, error) { return breaks(runLimit(t, seed, inv), inv) }) {
			t.Errorf("no seed of %d from 0 broke %q", n, inv)
		}
	}
}

// Each disk's heartbeat carries its pools' live blocks, as its index keeps them, with its fill.
func TestTheDiskHeartbeatCarriesEachPoolsLiveBlocks(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	c.write(pg0, chunkIn(pg0, 4, 0), 0, make([]byte, 3*core.BlockSize))
	c.settle()
	c.runFor(fillEvery)
	for d := range 3 {
		c.call(d, func(ctx *core.Context, r *Replica, _ *ReplicaOutput) {
			ds := r.diskState(ctx)
			if want := []PoolLive{{Pool: testPool, Live: 3}}; !slices.Equal(ds.Pools, want) || ds.Fill < 3 {
				t.Fatalf("disk %d reports pools %v of fill %d, want %v", d+1, ds.Pools, ds.Fill, want)
			}
		})
	}
}

// #272: three disks, each the primary of one PG and a member of the others', take more
// whole-chunk writes at once than their pools hold. As it begins each refuses a copy, its table marking
// it in maintenance, so each primary asks for its PG's next interval and holds the writes that arrive
// meanwhile, each in a pool buffer. Once the control plane starts the intervals asked for, and the client resends
// each write a full pool lost on arrival, every write is answered and every pool drains.
func TestAWriteBurstPastThePoolsEndsAnsweredOnceTheAskedIntervalsStart(t *testing.T) {
	t.Parallel()
	set := sim.DefaultSettings()
	set.PoolBytes, set.PoolReserve = 64<<20, RecoveryReserve(testConfig())
	set.PoolOn = map[uint32]int{3: 1 << 30}
	c := newRClusterOn(t, rtable(4, 2), sim.New(1, set))
	c.settle()
	var base [3]int
	for d := range base {
		base[d] = c.s.Node(uint32(d)).Pool().Used()
	}
	data := func(i int) []byte { return bytes.Repeat([]byte{byte(1 + i/3)}, core.ChunkSize) }
	at := func(i int) (core.PGID, core.ChunkID) {
		pg := core.PGID{Pool: testPool, Index: uint32(i % 3)}
		return pg, chunkIn(pg, 4, uint32(i/3))
	}
	mark := func(t *Table, d int) {
		for i := range t.Pools[0].PGs {
			for k := range t.Pools[0].PGs[i].Members[1:] {
				if m := &t.Pools[0].PGs[i].Members[1+k]; m.Disk == uint32(d+1) {
					m.Mark = MarkMaint
				}
			}
		}
	}
	for d, r := range c.reps {
		r.table = cloneTable(c.table)
		mark(&r.table, d)
	}
	ids := make([]core.RequestID, 72)
	for i := range ids {
		if i == 6 {
			for _, r := range c.reps {
				r.table = c.table
			}
		}
		pg, ch := at(i)
		ids[i] = c.write(pg, ch, 0, data(i))
		c.runFor(3_000)
	}
	c.settle()
	held := 0
	for _, r := range c.reps {
		for _, l := range r.leads {
			held += len(l.held)
		}
	}
	if held == 0 {
		t.Fatalf("no primary holds a write after the burst; asks %+v", c.asks)
	}
	for {
		asked := false
		next := c.next(func(tb *Table) {
			for _, a := range c.asks {
				if _, e := tb.entry(a.PG); e != nil && a.Interval == e.Interval {
					setInterval(tb, a.PG, e.Interval+1)
					asked = true
				}
			}
		})
		if !asked {
			break
		}
		c.publish(next, true)
		c.settle()
	}
	for i, id := range ids {
		if _, ok := c.cl.replies[id]; !ok {
			pg, ch := at(i)
			c.resend(id, pg, ch, 0, data(i))
			c.settle()
		}
		if _, ok := c.cl.replies[id]; !ok {
			t.Errorf("write %d unanswered after its resend", id)
		}
	}
	for d, r := range c.reps {
		for _, l := range r.leads {
			if len(l.held) > 0 {
				t.Errorf("disk %d still holds %d writes in PG %v", d+1, len(l.held), l.pg)
			}
		}
		if p := c.s.Node(uint32(d)).Pool(); p.Used()-base[d] >= core.ChunkSize {
			t.Errorf("disk %d's pool holds %d bytes, %d before the burst", d+1, p.Used(), base[d])
		}
	}
}
