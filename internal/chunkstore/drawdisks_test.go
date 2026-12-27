package chunkstore

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// slowOdds is the odds against a fault run's seed drawing a slow disk.
const slowOdds = 3

// drawSlow slows the disk of one of a run's nodes, in one seed of slowOdds, 2 to 100 times for the
// whole run, never failing, from a source of its own so a seed that draws none keeps its schedule.
// The seeds pinned for a bug they found (0, 22192, 29984) draw none.
func drawSlow(seed uint64, s *sim.Scheduler, nodes int) {
	rng := core.NewRand(seed ^ 0x5108)
	if rng.Chance(1, slowOdds) {
		s.Node(uint32(rng.Below(uint64(nodes)))).Disk(0).SetSlow(rng.Range(2, 100))
	}
}

// fullOdds is the odds against a replica run's seed drawing a small disk.
const fullOdds = 3

// drawDisks cuts a run's disks from its seed, from a source of its own so a seed that draws none
// keeps its schedule: in one seed of fullOdds one disk is small, segments drawn so the run's writes
// fill it in some seeds, and every log runs at the config a node scales to that disk, at a formula
// reserve. It returns no geometry, the default, otherwise. The seeds pinned for a bug they found
// (0, 243, 313) draw none.
func drawDisks(seed uint64, disks int, geo disklog.Geometry) ([]disklog.Geometry, func(*Config)) {
	rng := core.NewRand(seed ^ 0xf014)
	if !rng.Chance(1, fullOdds) {
		return nil, nil
	}
	segs := uint32(fullDrawMin + rng.Below(fullDrawSpan))
	geos := make([]disklog.Geometry, disks)
	for d := range geos {
		geos[d] = geo
	}
	geos[rng.Below(uint64(disks))] = disklog.Geometry{SegmentBlocks: smallSegmentBlocks, SegmentCount: segs}
	bytes := uint64(segs) * smallSegmentBlocks * core.BlockSize
	return geos, func(cfg *Config) {
		d := disklog.DefaultConfig().ScaledTo(bytes)
		cfg.Log.NoReserve, cfg.Log.Reserve = false, 0
		cfg.Log.MaxReplayBytes, cfg.Log.CompactionStepBytes = d.MaxReplayBytes, d.CompactionStepBytes
		cfg.CleanFree = smallCleanFree
	}
}

// A small disk has 36 to 51 segments of 256 KiB: 36 is the fewest a log scaled to the disk fits
// (ErrDiskTooSmall), and past about 50 the filler's writes fill none within a run.
const (
	fullDrawMin  = 36
	fullDrawSpan = 16
)

// filler writes fillBlocks new blocks at a time, fillPipe without a final answer within the request window, to
// chunks of every PG past those the runs check, until a write is refused for space or it has written fillMax blocks:
// in a run that drew a small disk, the members on it fill. A write refused otherwise stays outstanding and is sent
// again under its request ID, while the filler writes under its session and incarnation.
type filler struct {
	c *rcluster
	// as is the session and incarnation the filler writes under now, and view the table and floor a
	// session's client holds; shared holds the unanswered requests of the clients writing under the
	// same session, which the oldest it sends counts.
	as     func() (session, inc uint64)
	view   func(session uint64) (tbl *Table, floor uint64)
	shared []map[core.RequestID]core.Tick
	at     map[core.RequestID]core.Tick
	// sent is each outstanding write as last sent.
	sent map[core.RequestID]Update
	next uint32
	done bool
	// idle is when a filler that found no primary or no buffer tries again, and until, if set, when
	// it stops sending, refused writes too, so that a run can go quiet.
	idle, until core.Tick
}

const (
	fillBlocks = 16
	fillPipe   = 4
	fillMax    = 4096
	// fillChunk is the first chunk of a PG the filler writes; the runs check those below it.
	fillChunk = 16
)

func (f *filler) Ready() bool {
	for id := range f.at {
		if rp, ok := f.c.cl.replies[id]; ok && final(rp.Status) {
			f.done = f.done || rp.Status == StatusNoSpace
			delete(f.at, id)
			delete(f.sent, id)
		}
	}
	if now := f.c.s.Time(); now < f.idle || f.until != 0 && now >= f.until {
		return false
	}
	if f.refused() != 0 {
		return true
	}
	if f.done || f.next >= fillMax || len(f.at) >= fillPipe {
		return false
	}
	return len(f.at) == 0 || f.c.nextID+1-f.oldest() <= RequestWindow
}

// refused is the lowest request the filler holds a refusal to, sent resendRefusedAfter ago or more under the session
// and incarnation it writes under now, 0 for none.
func (f *filler) refused() core.RequestID {
	session, inc := f.as()
	var low core.RequestID
	for id, at := range f.at {
		rp, ok := f.c.cl.replies[id]
		if u := f.sent[id]; ok && !final(rp.Status) && f.c.s.Time()-at >= resendRefusedAfter && u.Session == session && u.Incarnation == inc && (low == 0 || id < low) {
			low = id
		}
	}
	return low
}

// oldest is the oldest request unanswered of the filler's and of the clients sharing its session.
func (f *filler) oldest() core.RequestID {
	o := slices.Min(slices.Collect(maps.Keys(f.at)))
	for _, at := range f.shared {
		for id := range at {
			o = min(o, id)
		}
	}
	return o
}

func (f *filler) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := f.c
	id := f.refused()
	u, k := f.sent[id], f.next/fillBlocks
	if id == 0 {
		pg := core.PGID{Pool: testPool, Index: k % 4}
		n := k / 4 * fillBlocks
		u = Update{Kind: KindWrite, PG: PGFields{PG: pg}, Chunk: chunkIn(pg, 4, fillChunk+n/core.BlocksPerChunk), Off: n % core.BlocksPerChunk * core.BlockSize, Len: fillBlocks * core.BlockSize}
		u.Session, u.Incarnation = f.as()
	}
	tbl, floor := f.view(u.Session)
	_, e := tbl.entry(u.PG.PG)
	lead, ok := e.primary()
	if !ok {
		f.idle = c.s.Time() + 1_000
		return acts
	}
	buf, err := ctx.Pool.AllocZeroed(fillBlocks * core.BlockSize)
	if err != nil {
		f.idle = c.s.Time() + 1_000
		return acts
	}
	if id == 0 {
		f.next += fillBlocks
		c.nextID++
		id = c.nextID
	} else if b, ok := c.cl.sent[id]; ok {
		c.cl.detach(b)
		ctx.Pool.Free(b)
	}
	delete(c.cl.replies, id)
	f.at[id] = c.s.Time()
	u.ID, u.Oldest, u.PG.Epoch, u.PG.Interval, u.Floor = id, uint64(f.oldest()), tbl.Epoch, e.Interval, floor
	f.sent[id] = u
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	ctx.Pool.Bytes(buf)[0] = byte(id)
	a.Msg.Buf = buf
	c.cl.sent[id] = buf
	return append(acts, a)
}

// TestAFillersRefusedWriteStaysOutstanding: seed 524288909 of TestNoPGServesReadsFromTwoPrimaries (#260) refuses the
// filler's write 308, and a copy of it reaches a primary later; the filler, holding no final answer to 308,
// names it as its oldest outstanding request, so no store raises the session's watermark past it and answers the copy
// stale, and sends it again once resendRefusedAfter has passed.
func TestAFillersRefusedWriteStaysOutstanding(t *testing.T) {
	c := newRCluster(t, rtable(4, 2))
	f := &filler{c: c, as: func() (uint64, uint64) { return 1, 1 }, view: func(uint64) (*Table, uint64) { return &c.table, 0 },
		at: map[core.RequestID]core.Tick{308: 0, 309: 0, 310: 0, 311: 0}, sent: map[core.RequestID]Update{308: {Session: 1, Incarnation: 1}}}
	c.cl.replies[308] = Response{Kind: KindReply, ID: 308, Status: StatusRefused}
	c.cl.replies[309] = Response{Kind: KindReply, ID: 309}
	f.Ready()
	if o := f.oldest(); o != 308 {
		t.Fatalf("the filler names %d as its oldest outstanding request, not its refused 308", o)
	}
	c.runFor(resendRefusedAfter)
	if !f.Ready() {
		t.Fatal("the filler is not ready to send its refused write again")
	}
}

// primaryDisks is the disks of a primary-change run on geo: drawn as drawDisks draws them when
// draw, unless the run keeps a conformance trace, whose plants scripts/conform.sh compares with
// the unplanted run of the same seed, or its seed is pinned for the bug it found (194).
func primaryDisks(seed uint64, draw bool, geo disklog.Geometry) ([]disklog.Geometry, func(*Config)) {
	if draw && seed != 194 && os.Getenv("CONFORM_DIR") == "" {
		if geos, edit := drawDisks(seed, 4, geo); geos != nil {
			return geos, edit
		}
	}
	return []disklog.Geometry{geo}, func(*Config) {}
}

// primaryFiller is the filler of a primary-change run whose disks geos drew a small one, writing
// under session 1 as its clients do for primaryFill, nil otherwise. It sends a refused write again
// under its ID, and a duplicated answer to the earlier send may come after that, so the client
// frees a request's buffer only once it is copied into each send of it still in the network.
func primaryFiller(c *rcluster, geos []disklog.Geometry, clients []*primaryClient) *filler {
	if len(geos) == 1 {
		return nil
	}
	f := &filler{c: c, as: func() (uint64, uint64) { return 1, 1 }, view: func(uint64) (*Table, uint64) { return &c.table, 0 },
		at: map[core.RequestID]core.Tick{}, sent: map[core.RequestID]Update{}, until: c.s.Time() + primaryFill}
	for _, pc := range clients {
		f.shared = append(f.shared, pc.at)
	}
	if c.cl.detach == nil {
		c.cl.detach = func(b core.IOBuf) { c.s.Detach(c.client.Node, b) }
		c.inv.Register(invAppliedOnce, func() error { return c.cl.once })
	}
	c.addClient(f)
	return f
}

// primaryFill is how long a primary-change run's filler writes.
const primaryFill = 30_000_000

// filling reports whether f, if any, has writes left to send before its disk fills or it stops.
func (f *filler) filling() bool {
	return f != nil && !f.done && f.next < fillMax && (f.until == 0 || f.c.s.Time() < f.until)
}

// busy reports whether r's clients or filler have writes left to send.
func (r *primaryRun) busy() bool {
	return r.fill.filling() || slices.ContainsFunc(r.clients, func(pc *primaryClient) bool { return pc.left > 0 })
}

// filled reports whether a store of c ends with its live blocks past its room or its log full.
func filled(c *rcluster) bool {
	return slices.ContainsFunc(c.reps, func(rep *Replica) bool {
		st := rep.Store()
		return st != nil && st.Room() > 0 && (st.Full() || st.Fill() >= st.Room())
	})
}

// The fenced read run and the peering run each draw a small disk in some seeds, which the filler
// fills in some of those, while their invariants hold. The peering run fills one in about 8 of 160 seeds, so it goes on
// past the others until it did.
func TestTheRunsDrawFullDisks(t *testing.T) {
	t.Parallel()
	const runs = 30
	var reads, peers []uint64
	peering := func(seed uint64) {
		pr, err := runPrimaryRun(t, seed, nil, false)
		if err != nil {
			t.Fatalf("peering run, seed %d: %v", seed, err)
		}
		if pr.fill != nil && filled(pr.c) {
			peers = append(peers, seed)
		}
	}
	for seed := range uint64(runs) {
		var rr *readRun
		if err := runFuzzedReadRun(t, seed, true, false, func(_ *testing.T, r *readRun) *fuzzer { rr = r; return nil }, nil); err != nil {
			t.Fatalf("read run, seed %d: %v", seed, err)
		}
		if rr.fill != nil && filled(rr.d.rcluster) {
			reads = append(reads, seed)
		}
		peering(seed)
	}
	met := seeds.Meet(t, runs, seeds.For(8, 160), func() bool { return len(peers) != 0 }, peering)
	t.Logf("of %d seeds, the read run fills a disk in %v, the peering run in %v", runs, reads, peers)
	if len(reads) == 0 || !met {
		t.Fatalf("of %d seeds, the read run fills a disk in %v, the peering run in %v", runs, reads, peers)
	}
}

// logFull reports whether node n runs a store whose log has no room for a decision, which its
// heartbeats say.
func (r *primaryRun) logFull(n int) bool {
	st := r.c.reps[n].Store()
	return r.c.s.Node(uint32(n)).Up() && st != nil && st.Full()
}

// failFull marks down each disk whose log is full, as the control plane's detector does on the
// heartbeat that says so, and reports whether it marked any: a PG activates only once every up
// member logged its decision, so a full disk left up would wedge its PGs. The real control plane
// keeps it down while full; inject marks no full disk up.
func (r *primaryRun) failFull() bool {
	if r.a.cp != nil || r.a.det != nil {
		return false
	}
	marked := false
	for n, id := range r.c.ids {
		if _, down := r.a.down[id]; !down && r.logFull(n) {
			r.a.down[id], r.tainted[id], marked = r.c.s.Time(), true, true
		}
	}
	return marked
}
