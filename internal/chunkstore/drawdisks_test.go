package chunkstore

import (
	"maps"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// slowOdds is the odds against a fault run's seed drawing a slow disk.
const slowOdds = 3

// drawSlow slows the disk of one of a run's nodes, in one seed of slowOdds, 2 to 100 times for the
// whole run, never failing, from a source of its own so a seed that draws none keeps its schedule.
// The seeds pinned for a bug they found (0, 22192, 29984, 62002) draw none.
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
	// idle is when a filler that found no primary or no buffer tries again.
	idle core.Tick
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
	if f.c.s.Time() < f.idle {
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
