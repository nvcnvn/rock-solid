package node

import (
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

var (
	faultCostOut   = flag.String("fault-cost", "", "write the fault-cost table to this file (scripts/fault-cost.sh)")
	faultCostSeeds = flag.Int("fault-cost-seeds", 0, "seeds of each scenario in place of its own")
	faultCostRows  = flag.String("fault-cost-rows", "", "the scenarios to run, split by commas, all when empty")
)

// faultCostColumns heads the table: each number but lost, a sum, is the mean over the scenario's seeds.
const faultCostColumns = "scenario\tstopped_s\tlate_s\tleader_changes\tdown_marks\tcopied\tshort_s\tlost"

const (
	// costStop is the shortest time a write waits for its acknowledgment that counts as writes stopped.
	costStop = 500_000
	// costPause is a PG's shortest pause between an answer and its next write.
	costPause = 200_000
	// costBlocks is the blocks of a PG's chunk. No write reuses one, so a lost write is still missing at the end.
	costBlocks = core.ChunkSize / core.BlockSize
	// costLead and costSettle are how long a scenario runs before its fault and on once it ended.
	costLead, costSettle = 5 * Interval, 20 * Interval
	// costRead is the blocks of one read that checks them.
	costRead = 64
	// costReads is the bit a read's token sets beside its PG.
	costReads = uint64(1) << 32
)

// faultScenario is a row of the fault-cost table: fault acts on a cluster under writes, or with reads under reads alone,
// which then runs on until dur past the fault's start and costSettle more.
type faultScenario struct {
	name  string
	seeds int
	dur   core.Tick
	reads bool
	fault func(c *costRun)
}

var faultScenarios = []faultScenario{
	{"node-reboot", 6, 60 * Interval, false, func(c *costRun) { c.r.s.CrashFor(c.node, 30*Interval) }},
	{"node-dead", 2, 720 * Interval, false, func(c *costRun) { c.r.s.CrashFor(c.node, 7200*Interval) }},
	{"node-dead-under-reads", 6, 60 * Interval, true, func(c *costRun) { c.r.s.CrashFor(c.node, 7200*Interval) }},
	{"network-cut", 6, 60 * Interval, false, func(c *costRun) {
		c.links(func(peer uint32) { c.r.s.Partition(c.node, peer, false) })
		c.run(20 * Interval)
		c.links(func(peer uint32) { c.r.s.Heal(c.node, peer) })
	}},
	{"drive-hang-once", 6, 60 * Interval, false, func(c *costRun) { c.hang(1, c.drive(c.node)) }},
	{"drive-hang-repeat", 6, 150 * Interval, false, func(c *costRun) { c.hang(15, c.drive(c.node)) }},
	{"shared-drive-hang-repeat", 18, 150 * Interval, false, func(c *costRun) {
		c.hang(15, c.drive(c.node), c.drive(firstVoter), c.drive(firstVoter+1), c.drive(firstVoter+2))
	}},
	{"drive-slow-100x", 6, 150 * Interval, false, func(c *costRun) { c.slow(c.drive(c.node)) }},
	{"all-drives-slow-100x", 6, 150 * Interval, false, func(c *costRun) {
		c.slow(c.drive(firstStore), c.drive(firstStore+1), c.drive(firstStore+2), c.drive(firstStore+3))
	}},
	{"leader-dies-disk-down", 6, 220 * Interval, false, func(c *costRun) {
		c.r.s.CrashFor(c.node, 60*Interval)
		c.run(20 * Interval)
		c.r.crash(uint32(c.r.leader())+firstVoter, 20*Interval, c.r.s.Time()+20*Interval)
	}},
	{"leader-and-node-die", 6, 60 * Interval, false, func(c *costRun) {
		c.r.s.CrashFor(c.node, 40*Interval)
		c.r.crash(uint32(c.r.leader())+firstVoter, 20*Interval, c.r.s.Time()+20*Interval)
	}},
}

// costRow is what a scenario cost: how long the worst PG's writes were stopped, over the run and from the
// middle of the fault on, control-plane leader changes, down marks, chunk copies recovered, how long the worst PG
// had fewer than all its copies, and acknowledged writes that don't read back or that a copy lacks.
type costRow struct {
	stopped, late                core.Tick
	leaders, downs, copied, lost int
	short                        core.Tick
}

// costRun is a nodes run under a three-copy pool with a chunk client that keeps one write out per PG.
type costRun struct {
	r  *nodesRun
	at core.NodeID
	cl *chunkstore.Client
	// node is the storage node that fails: one whose drive is a primary, and not node 4, whose session the client writes under.
	node uint32
	// nodeOf is each disk's node.
	nodeOf map[uint32]uint32
	out    chunkstore.ClientOutput
	pgs    []costPG
	pause  core.Tick
	row    costRow
	term   uint64
	epoch  uint64
	up     map[uint32]bool
	// quiet stops the writes, and reads has the clients read in their place.
	quiet, reads bool
	poke         core.Tick
	// lose plants lost writes: the first write due from each of these times on counts as acknowledged and is never sent.
	lose []core.Tick
}

type costPG struct {
	file chunkstore.File
	// chunk is the chunk the PG's writes go to, off its offset in the file.
	chunk core.ChunkID
	off   uint64
	n     uint64
	out   bool
	next  core.Tick
	// since is when the write or read out was due.
	since core.Tick
	stops [][2]core.Tick
	// acked holds the blocks whose write was acknowledged, bad those a read or a copy doesn't have.
	acked, bad [costBlocks]bool
	short      core.Tick
	shortFrom  core.Tick
}

func (c *costRun) drive(node uint32) *sim.Disk { return c.r.s.Node(node).Disk(0) }

func (c *costRun) links(f func(peer uint32)) {
	for id := uint32(firstVoter); id <= c.at.Node; id++ {
		if id != c.node {
			f(id)
		}
	}
}

// hang hangs ds together for 3 s of each 10 s, n times.
func (c *costRun) hang(n int, ds ...*sim.Disk) {
	for range n {
		for _, d := range ds {
			d.Hang(true)
		}
		c.run(3 * Interval)
		for _, d := range ds {
			d.Hang(false)
		}
		c.run(7 * Interval)
	}
}

func (c *costRun) slow(ds ...*sim.Disk) {
	for _, d := range ds {
		d.SetSlow(100)
	}
	c.run(150 * Interval)
	for _, d := range ds {
		d.SetSlow(1)
	}
}

func newCostRun(t *testing.T, seed uint64) *costRun {
	r := newNodesRun(t, seed, loopPlants{})
	r.noMount = true
	for i := range devicesOn {
		r.s.Node(uint32(firstStore + i)).Disk(0).SetSlow(1)
	}
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.rep3()
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	c := &costRun{r: r, up: map[uint32]bool{}, nodeOf: map[uint32]uint32{}}
	c.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: r.ns[0].nl.N.sess.Session(), Incarnation: 1})
	r.s.AddNode(runClock, nil, func(n *sim.Node) { c.at = n.Start(sim.MachineFunc(c.onEvent), nil) })
	ctl := r.vs[r.leader()].h.Control()
	table := ctl.Table().Pools[0].PGs
	ctl.EachDisk(func(d meta.DiskEntry) {
		c.nodeOf[d.ID] = d.Node
		if c.node == 0 && d.Node != firstStore && slices.ContainsFunc(table, func(e chunkstore.PGEntry) bool { return e.Members[0].Disk == d.ID }) {
			c.node = d.Node
		}
	})
	pgs := uint32(len(table))
	for i := range pgs {
		for x := uint32(0); ; x++ {
			if id := (core.ChunkID{Volume: 1, Inode: 7, Index: x}); core.PGIndexOf(id.Hash(), pgs) == i {
				c.pgs = append(c.pgs, costPG{file: chunkstore.File{Pool: runPool, Volume: 1, Inode: 7}, chunk: id, off: uint64(x) * core.ChunkSize})
				break
			}
		}
	}
	r.begin = func(dm *devMachine) {
		for _, rec := range dm.dl.Out.Trace {
			if rec.Name == trace.OutRecovered {
				c.row.copied++
			}
		}
		dm.dl.Out.Trace = dm.dl.Out.Trace[:0]
	}
	return c
}

// ctx is ctx with a pool that lets the client free a buffer a send in the network still names.
func (c *costRun) ctx(ctx *core.Context) *core.Context {
	d := *ctx
	d.Pool = detachPool{ctx.Pool, c.r.s, c.at.Node}
	return &d
}

func (c *costRun) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	ctx = c.ctx(ctx)
	c.out.Reset()
	c.cl.OnEvent(ctx, ev, &c.out)
	return c.done(ctx, acts)
}

func (c *costRun) done(ctx *core.Context, acts []core.Action) []core.Action {
	now := c.r.s.Time()
	for _, d := range c.out.Done {
		p, read := &c.pgs[d.Token&^costReads], d.Token&costReads != 0
		if d.Status != chunkstore.StatusOK {
			if !read {
				c.r.t.Fatalf("a write was answered %v", d.Status)
			}
			p.out = false
			continue
		}
		if read {
			c.check(p, (d.Off-p.off)/core.BlockSize, ctx.Pool.Bytes(d.Buf))
			ctx.Pool.Free(d.Buf)
		} else {
			p.acked[p.n-1] = true
		}
		p.waited(now)
		p.out, p.next = false, now+c.pause
	}
	return append(acts, c.out.Actions...)
}

// mark is what write n of a PG fills its block's first bytes with.
func mark(n uint64) uint64 { return n + 1 }

// check marks as bad each acknowledged block from first on that data does not hold.
func (c *costRun) check(p *costPG, first uint64, data []byte) {
	for i := uint64(0); i < uint64(len(data))/core.BlockSize; i++ {
		if b := first + i; p.acked[b] && binary.LittleEndian.Uint64(data[i*core.BlockSize:]) != mark(b) {
			p.bad[b] = true
		}
	}
}

// waited counts the wait of the write or read due at since as time stopped when it was longer than costStop.
func (p *costPG) waited(now core.Tick) {
	if now-p.since > costStop {
		p.stops = append(p.stops, [2]core.Tick{p.since, now})
	}
	p.since = 0
}

func (c *costRun) call(f func(ctx *core.Context)) {
	c.r.s.Node(c.at.Node).Call(c.at, func(ctx *core.Context, acts []core.Action) []core.Action {
		ctx = c.ctx(ctx)
		c.out.Reset()
		f(ctx)
		return c.done(ctx, acts)
	})
}

// look hands the client the leader's newest table, counts what the leader changed and sends what is due.
func (c *costRun) look() {
	now := c.r.s.Time()
	if l := c.r.leader(); l >= 0 {
		h := c.r.vs[l].h
		if t := h.Shard().Raft().Term(); t != c.term {
			c.term = t
			c.row.leaders++
		}
		h.Control().EachDisk(func(d meta.DiskEntry) {
			if c.up[d.ID] && !d.Up {
				c.row.downs++
			}
			c.up[d.ID] = d.Up
		})
		t := h.Control().Table()
		if t.Epoch > c.cl.Epoch() {
			h.Control().EachDisk(func(d meta.DiskEntry) { c.cl.SetAddr(d.ID, core.NodeID{Node: d.Node, Loop: uint32(d.Device&0xff) + 1}) })
			c.call(func(ctx *core.Context) { c.cl.SetTable(ctx, *t, &c.out) })
		}
		if t.Epoch != c.epoch {
			c.epoch = t.Epoch
			for i := range c.pgs {
				c.pgs[i].full(whole(&t.Pools[0], i), now)
			}
		}
	}
	// A simulated loop left idle for core.StopAfter takes its next message for the end of a stop of its process, which
	// restarts the age of a hung disk's I/O (#244); a real loop's wait ends on the message.
	if now >= c.poke {
		c.poke = now + core.StopAfter/4
		for _, sr := range c.r.ns {
			if c.r.s.Node(sr.id).Up() {
				sr.dms[0].post(func(*core.Context) {})
			}
		}
	}
	for i := range c.pgs {
		p := &c.pgs[i]
		if p.out || c.quiet || now < p.next {
			continue
		}
		if p.since == 0 {
			p.since = now
		}
		if c.reads {
			c.read(i, p.n-1, 1)
			continue
		}
		if p.n == costBlocks {
			c.r.t.Fatalf("PG %d has written every block: a longer pause or a shorter scenario", i)
		}
		p.n++
		if len(c.lose) > 0 && now >= c.lose[0] {
			c.lose, p.acked[p.n-1], p.since, p.next = c.lose[1:], true, 0, now+c.pause
			continue
		}
		p.out = true
		c.call(func(ctx *core.Context) {
			data := make([]byte, core.BlockSize)
			binary.LittleEndian.PutUint64(data, mark(p.n-1))
			if err := c.cl.Write(ctx, uint64(i), p.file, p.off+(p.n-1)*core.BlockSize, data, true, &c.out); err != nil {
				c.r.t.Fatal(err)
			}
		})
	}
}

// read reads n blocks of PG i from block b on.
func (c *costRun) read(i int, b, n uint64) {
	p := &c.pgs[i]
	p.out = true
	c.call(func(ctx *core.Context) {
		if err := c.cl.Read(ctx, costReads|uint64(i), p.file, p.off+b*core.BlockSize, uint32(n*core.BlockSize), &c.out); err != nil {
			c.r.t.Fatal(err)
		}
	})
}

// whole reports whether PG i of pt has all its copies, on disks that are up and recovered.
func whole(pt *chunkstore.PoolTable, i int) bool {
	e := &pt.PGs[i]
	return e.Recovered && len(e.Members) == int(pt.Replicas) && !slices.ContainsFunc(e.Members, down)
}

func down(m chunkstore.Member) bool { return m.Mark == chunkstore.MarkDown }

// full has the PG whole or short of copies from now on.
func (p *costPG) full(whole bool, now core.Tick) {
	if p.shortFrom != 0 {
		p.short += now - p.shortFrom
	}
	p.shortFrom = now
	if whole {
		p.shortFrom = 0
	}
}

func (c *costRun) run(d core.Tick) {
	for end := c.r.s.Time() + d; c.r.s.Time() < end && !c.r.stopped(); {
		c.r.step()
		c.look()
	}
}

// within runs until done, two minutes at most.
func (c *costRun) within(what string, done func() bool) {
	for end := c.r.s.Time() + 120*Interval; !done(); c.run(1) {
		if c.r.s.Time() >= end || c.r.stopped() {
			c.r.t.Fatalf("after two minutes, %s", what)
		}
	}
}

// verify compares every copy of every acknowledged block with what was written, then reads each back, and counts as lost
// each that a copy or the read doesn't hold. The copies come first: a read can repair one.
func (c *costRun) verify() {
	c.quiet = true
	c.within("a write is still out", func() bool { return c.cl.Pending() == 0 })
	var pt *chunkstore.PoolTable
	c.within("a PG is still copying", func() bool {
		l := c.r.leader()
		if l < 0 {
			return false
		}
		pt = &c.r.vs[l].h.Control().Table().Pools[0]
		return !slices.ContainsFunc(pt.PGs, func(e chunkstore.PGEntry) bool { return !e.Recovered && !slices.ContainsFunc(e.Members, down) })
	})
	for i := range c.pgs {
		p := &c.pgs[i]
		for _, m := range pt.PGs[i].Members {
			if !down(m) {
				c.compare(p, m.Disk)
			}
		}
	}
	for i := range c.pgs {
		p := &c.pgs[i]
		for b := uint64(0); b < p.n; b += costRead {
			p.out = true
			c.within("a block doesn't read back", func() bool {
				if p.out && c.cl.Pending() == 0 {
					c.read(i, b, min(costRead, costBlocks-b))
				}
				return !p.out
			})
		}
		for _, bad := range p.bad {
			if bad {
				c.row.lost++
			}
		}
	}
}

// compare marks as bad each acknowledged block of p whose copy on disk does not hold its write.
func (c *costRun) compare(p *costPG, disk uint32) {
	es := c.extents(p, disk)
	for b, acked := range p.acked {
		if lba, ok := lbaOf(es, b); acked {
			if !ok {
				p.bad[b] = true
				continue
			}
			c.check(p, uint64(b), c.drive(c.nodeOf[disk]).Read(lba, 1))
		}
	}
}

// extents are where disk keeps p's chunk.
func (c *costRun) extents(p *costPG, disk uint32) []chunkstore.Extent {
	return c.r.ns[c.nodeOf[disk]-firstStore].dms[0].dl.D.Store().Index().Extents(nil, runPool, p.chunk, 0)
}

// lbaOf is where es keep block b.
func lbaOf(es []chunkstore.Extent, b int) (core.LBA, bool) {
	i := slices.IndexFunc(es, func(e chunkstore.Extent) bool { return b >= int(e.First) && b < int(e.First)+int(e.Count) })
	if i < 0 {
		return 0, false
	}
	lba := es[i].BlockLBA(uint16(b))
	return lba, lba != 0
}

// cost runs s at seed and returns its row; plant, when not nil, changes the run before its first write.
func (s *faultScenario) cost(t *testing.T, seed uint64, plant func(c *costRun)) costRow {
	c := newCostRun(t, seed)
	c.pause = max(costPause, (costLead+s.dur+costSettle)/(costBlocks-24))
	for i := range c.pgs {
		c.pgs[i].next = c.r.s.Time() + core.Tick(i+1)*c.pause/core.Tick(len(c.pgs))
	}
	if plant != nil {
		plant(c)
	}
	c.run(costLead)
	for i := range c.pgs {
		if p := &c.pgs[i]; p.n < 5 {
			t.Fatalf("PG %d took %d writes before the fault", i, p.n)
		}
	}
	if s.reads {
		c.quiet = true
		c.within("a write is still out", func() bool { return c.cl.Pending() == 0 })
		c.quiet, c.reads = false, true
	}
	from := c.r.s.Time()
	for i := range c.pgs {
		c.pgs[i].stops, c.pgs[i].short = nil, 0
	}
	c.row = costRow{}
	s.fault(c)
	c.run(from + s.dur - c.r.s.Time())
	c.run(costSettle)
	now := c.r.s.Time()
	for i := range c.pgs {
		p := &c.pgs[i]
		if p.since != 0 {
			p.waited(now)
		}
		p.full(p.shortFrom == 0, now)
		var stopped, late core.Tick
		for _, g := range p.stops {
			stopped += g[1] - g[0]
			late += g[1] - min(g[1], max(g[0], from+s.dur/2))
		}
		c.row.stopped, c.row.late, c.row.short = max(c.row.stopped, stopped), max(c.row.late, late), max(c.row.short, p.short)
	}
	row := c.row
	c.reads = false
	c.verify()
	row.lost = c.row.lost
	if err := c.r.inv.Check(); err != nil {
		t.Fatal(err)
	}
	return row
}

// The fault-cost table: what each fault costs a cluster of four storage nodes of one drive each, under writes.
func TestFaultCost(t *testing.T) {
	if *faultCostOut == "" {
		t.Skip("scripts/fault-cost.sh runs it")
	}
	defer func(was []int) { devicesOn = was }(devicesOn)
	devicesOn = []int{1, 1, 1, 1}
	runs := make([][]costRow, len(faultScenarios))
	t.Run("run", func(t *testing.T) {
		for i, s := range faultScenarios {
			if only := *faultCostRows; only != "" && !slices.Contains(strings.Split(only, ","), s.name) {
				continue
			}
			runs[i] = make([]costRow, s.seeds)
			if *faultCostSeeds > 0 {
				runs[i] = make([]costRow, *faultCostSeeds)
			}
			for seed := range runs[i] {
				t.Run(fmt.Sprintf("%s/%d", s.name, seed), func(t *testing.T) {
					t.Parallel()
					runs[i][seed] = s.cost(t, uint64(seed), nil)
				})
			}
		}
	})
	var b, each strings.Builder
	b.WriteString(faultCostColumns + "\n")
	for i, s := range faultScenarios {
		if runs[i] == nil {
			continue
		}
		var sum costRow
		for seed, r := range runs[i] {
			fmt.Fprintf(&each, "\nROW\t%s\t%d\t%s", s.name, seed, r.cells(1))
			sum.stopped, sum.late, sum.short = sum.stopped+r.stopped, sum.late+r.late, sum.short+r.short
			sum.leaders, sum.downs, sum.copied, sum.lost = sum.leaders+r.leaders, sum.downs+r.downs, sum.copied+r.copied, sum.lost+r.lost
		}
		fmt.Fprintf(&b, "%s\t%s\n", s.name, sum.cells(len(runs[i])))
	}
	t.Log(each.String())
	if err := os.WriteFile(*faultCostOut, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cells is r, a sum over n seeds, under faultCostColumns.
func (r costRow) cells(n int) string {
	mean := func(x float64) string { return fmt.Sprintf("%.1f", x/float64(n)) }
	return strings.Join([]string{mean(float64(r.stopped) / 1e6), mean(float64(r.late) / 1e6), mean(float64(r.leaders)), mean(float64(r.downs)),
		mean(float64(r.copied)), mean(float64(r.short) / 1e6), fmt.Sprint(r.lost)}, "\t")
}

// A write acknowledged and never stored 1, 15 or 45 s into a fault is lost, and so is one that a single copy lacks,
// whatever the clients write after them.
func TestFaultCostCountsEachLostWrite(t *testing.T) {
	defer func(was []int) { devicesOn = was }(devicesOn)
	devicesOn = []int{1, 1, 1, 1}
	t.Run("run", func(t *testing.T) {
		for _, s := range faultScenarios {
			t.Run(s.name, func(t *testing.T) {
				t.Parallel()
				at := []core.Tick{costLead + Interval, costLead + 15*Interval, costLead + 45*Interval}
				if s.reads {
					at = []core.Tick{costLead - Interval}
				}
				var c *costRun
				row := s.cost(t, 0, func(r *costRun) {
					c = r
					for _, d := range at {
						c.lose = append(c.lose, c.r.s.Time()+d)
					}
				})
				if row.lost != len(at) {
					t.Errorf("%d acknowledged writes lost, %d were planted", row.lost, len(at))
				}
				p, b := &c.pgs[0], 0
				for !p.acked[b] || p.bad[b] {
					b++
				}
				table := c.r.vs[c.r.leader()].h.Control().Table().Pools[0].PGs
				ms := slices.DeleteFunc(slices.Clone(table[0].Members), down)
				disk := ms[len(ms)-1].Disk
				lba, ok := lbaOf(c.extents(p, disk), b)
				if !ok {
					t.Fatalf("disk %d keeps no copy of block %d", disk, b)
				}
				c.drive(c.nodeOf[disk]).Put(lba, make([]byte, core.BlockSize))
				c.row.lost = 0
				c.verify()
				if c.row.lost != len(at)+1 {
					t.Errorf("%d acknowledged writes lost with one copy of another zeroed, want %d", c.row.lost, len(at)+1)
				}
			})
		}
	})
}

// Every scenario has its row in the baseline and every row its scenario, so one can't leave the table unseen.
func TestFaultCostBaselineNamesEveryScenario(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/fault-cost.tsv")
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if name, _, _ := strings.Cut(line, "\t"); line != faultCostColumns && !strings.HasPrefix(name, "margin") && !strings.HasPrefix(name, "#") {
			rows = append(rows, name)
		}
	}
	var want []string
	for _, s := range faultScenarios {
		want = append(want, s.name)
	}
	if !slices.Equal(rows, want) {
		t.Errorf("scripts/fault-cost.tsv has rows %v, the scenarios are %v: scripts/fault-cost.sh --update", rows, want)
	}
}
