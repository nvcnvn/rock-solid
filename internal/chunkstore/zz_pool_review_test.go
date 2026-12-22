package chunkstore

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

var (
	zzN     = flag.Int("zz.n", 30, "")
	zzFirst = flag.Uint64("zz.first", 372000, "")
	zzBig   = flag.Bool("zz.big", false, "")
)

type zzOp struct {
	seq         uint64
	c, off, n   int
	punch, held bool
}

// zzLoad is random clients against a plain model: each block's writes in the order submitted, and which is acknowledged.
type zzLoad struct {
	*harness
	r        *core.Rand
	seed     uint64
	geo      disklog.Geometry
	mk       func() *sim.Pool
	open     map[uint64]zzOp
	hist     map[[2]int][]zzOp // per block, submitted since the last acknowledged one, that one first
	seq      uint64
	noSpace  int
	failed   int
	crashes  int
	peakRes  int
	acked    map[[2]int]uint64
	z        int
	zv       uint64
	zb       int
	interval uint32
	gatedIDs []uint64
}

func (l *zzLoad) submit(c, off, n int, punch bool) bool {
	buf := core.NoBuf
	if !punch {
		var err error
		if buf, err = l.pool.Alloc(n * core.BlockSize); err != nil {
			return false
		}
	}
	l.seq++
	o := zzOp{seq: l.seq, c: c, off: off, n: n, punch: punch}
	if !punch {
		b := l.pool.Bytes(buf)
		for i := 0; i < n; i++ {
			clear(b[i*core.BlockSize : (i+1)*core.BlockSize])
			binary.LittleEndian.PutUint64(b[i*core.BlockSize:], l.seq)
			binary.LittleEndian.PutUint64(b[(i+1)*core.BlockSize-8:], l.seq)
		}
	}
	for b := off; b < off+n; b++ {
		l.hist[[2]int{c, b}] = append(l.hist[[2]int{c, b}], o)
	}
	id := l.id()
	l.open[id] = o
	rq := Request{ID: id, Pool: testPool, Chunk: chunk(uint32(c)), Off: uint32(off * core.BlockSize), Len: uint32(n * core.BlockSize), Buf: buf}
	if punch {
		l.s.Punch(&l.ctx, rq, &l.out)
	} else {
		l.s.Write(&l.ctx, rq, &l.out)
	}
	l.take()
	return true
}

func (l *zzLoad) answers() (n int) {
	for id, o := range l.open {
		rp, ok := l.replies[id]
		if !ok {
			continue
		}
		delete(l.open, id)
		delete(l.replies, id)
		n++
		if rp.Err != nil {
			if errors.Is(rp.Err, disklog.ErrNoSpace) {
				l.noSpace++
			} else {
				l.failed++
				if l.failed < 3 {
					l.t.Logf("seed %d: %+v: %v", l.seed, o, rp.Err)
				}
			}
			continue
		}
		for b := o.off; b < o.off+o.n; b++ {
			k := [2]int{o.c, b}
			h := l.hist[k]
			for i := range h {
				if h[i].seq == o.seq {
					h = h[i:]
					break
				}
			}
			l.hist[k] = h
			l.acked[k] = max(l.acked[k], o.seq)
		}
	}
	return n
}

func (l *zzLoad) idle() {
	l.tick(second / 10)
	l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
	l.take()
}

func (l *zzLoad) state() string {
	cl := ""
	for _, p := range l.s.cl.passes {
		cl += fmt.Sprintf(" [seg %d phase %d reads %d issued %d/%d copied %d copies %d]", p.job.segment, p.job.phase, p.job.reads, p.job.issued, len(p.job.listed), p.job.copied, p.job.copies)
	}
	return fmt.Sprintf("seed %d: %d open, free %d outside %d stalled %v full %v, pool avail %d %+v, clean %+v%s pieceWait %v checkpointing %v relog %+v", l.seed, len(l.open), l.s.Log().FreeSegments(), l.s.Log().FreeOutsideReserve(),
		l.s.Log().Stalled(), l.s.Full(), l.pool.Available(), l.pool.Use(), l.s.CleanStats(), cl, l.s.pieceWait, l.s.checkpointing, l.s.cl.relog)
}

func (l *zzLoad) drain(why string) {
	last := l.ctx.Now
	for steps := 0; len(l.open) > 0 || len(l.queue) > 0 || len(l.held) > 0; steps++ {
		if !l.step() {
			l.idle()
		}
		if l.answers() > 0 {
			last = l.ctx.Now
		}
		if len(l.open) > 0 && l.ctx.Now-last > 120*second || steps > 3_000_000 {
			l.t.Fatalf("HANG %s: %s", why, l.state())
		}
	}
}

func (l *zzLoad) verify(why string) {
	const step = 16
	for c := range zzChunksOf(l.hist) {
		for at := 0; at < core.BlocksPerChunk; at += step {
			got := l.readAgain(chunk(uint32(c)), uint32(at*core.BlockSize), step*core.BlockSize)
			for b := at; b < at+step; b++ {
				h := l.hist[[2]int{c, b}]
				g := got[(b-at)*core.BlockSize:][:core.BlockSize]
				s, e := binary.LittleEndian.Uint64(g), binary.LittleEndian.Uint64(g[core.BlockSize-8:])
				ok := len(h) == 0 && s == 0
				for _, o := range h {
					ok = ok || s == e && (o.punch && s == 0 || !o.punch && s == o.seq)
				}
				ok = ok || s == 0 && e == 0 && l.acked[[2]int{c, b}] == 0
				if !ok {
					l.t.Fatalf("DATA %s seed %d chunk %d block %d reads %d/%d, want one of %+v", why, l.seed, c, b, s, e, h)
				}
			}
		}
	}
}

func zzChunksOf(h map[[2]int][]zzOp) map[int]bool {
	m := map[int]bool{}
	for k := range h {
		m[k[0]] = true
	}
	return m
}

// hold leaves n more blocks undecided in chunk z, gated in the PG's interval.
func (l *zzLoad) hold(n int) {
	for range n {
		// A gated write takes a second buffer for its members and fails without one.
		if l.zb == core.BlocksPerChunk || l.pool.LargestFree() < 8*core.BlockSize {
			return
		}
		buf, err := l.pool.Alloc(core.BlockSize)
		if err != nil {
			return
		}
		b := l.pool.Bytes(buf)
		clear(b)
		binary.LittleEndian.PutUint64(b, uint64(l.zb)+77)
		id := l.id()
		l.gatedIDs = append(l.gatedIDs, id)
		l.s.Write(&l.ctx, Request{ID: id, Pool: testPool, Chunk: chunk(uint32(l.z)), Off: uint32(l.zb * core.BlockSize), Len: core.BlockSize, Buf: buf, Interval: l.interval, Gated: true}, &l.out)
		l.take()
		l.zb++
	}
}

// decide has the PG take every held write it logged.
func (l *zzLoad) decide() {
	if l.zb == 0 {
		return
	}
	l.drain("before the decision")
	from := l.ctx.Now
	for _, id := range l.gatedIDs {
		for {
			if _, ok := l.durableAt[id]; ok {
				break
			}
			if rp, ok := l.replies[id]; ok && rp.Err != nil {
				l.noSpace++
				break
			}
			if slices.ContainsFunc(l.s.ops, func(o op) bool { return o.kind != 0 && o.req.ID == id && o.err != nil }) {
				l.noSpace++ // no buffer for its members' copy: nothing after it in the chunk is checked
				break
			}
			if !l.step() {
				l.idle()
			}
			if l.ctx.Now-from > 200*second {
				for i := range l.s.ops {
					if o := &l.s.ops[i]; o.kind != 0 && o.req.ID == id {
						l.t.Logf("op err %v noSpace %d", o.err, l.noSpace)
					}
				}
				l.t.Fatalf("HANG held write %d: %s", id, l.state()[:300])
			}
		}
	}
	l.gatedIDs = nil
	v := uint64(l.s.Newest(testPool, chunk(uint32(l.z))))
	st, _ := l.peerState(0, 1)
	for _, c := range st {
		if c.Chunk == chunk(uint32(l.z)) && c.Whole != v && l.noSpace == 0 && l.crashes == 0 {
			l.t.Fatalf("seed %d: held chunk whole at %x, newest %x", l.seed, c.Whole, v)
		}
	}
	l.interval++
	id := l.persist(0, 1, l.interval, nil)
	l.drain("the decision")
	for i := 0; i < 1200; i++ {
		if _, ok := l.replies[id]; ok {
			break
		}
		if !l.step() {
			l.idle()
		}
	}
	rp, ok := l.replies[id]
	if !ok {
		l.t.Fatalf("HANG decision: %s", l.state())
	}
	if rp.Err != nil {
		l.t.Logf("seed %d: decision failed: %v", l.seed, rp.Err)
		l.noSpace++
		return
	}
	if v != 0 {
		if _, err := l.s.Settle(&l.ctx, testPool, chunk(uint32(l.z)), v, &l.out); err != nil {
			l.t.Fatalf("seed %d: settle: %v", l.seed, err)
		}
		l.take()
	}
	l.drain("after the decision")
	for b := range l.zb {
		got := l.readAgain(chunk(uint32(l.z)), uint32(b*core.BlockSize), core.BlockSize)
		if g := binary.LittleEndian.Uint64(got); g != uint64(b)+77 && l.noSpace == 0 && l.crashes == 0 {
			l.t.Fatalf("DATA held seed %d block %d of %d reads %d", l.seed, b, l.zb, g)
		}
	}
	l.z, l.zb = l.z+1, 0
}

func (l *zzLoad) crash() {
	l.crashes++
	l.gatedIDs = nil
	l.disk.CrashRandom(l.r)
	l.queue, l.held, l.out = nil, nil, Output{}
	l.unsettled = false
	l.calls.ForgetAll()
	l.open = map[uint64]zzOp{}
	l.pool = l.mk()
	l.ctx.Pool = l.pool
	l.abandoned = 0
	closeStore(l.t, l.s, l.pages)
	l.s = newStore(l.cfg)
	l.s.metaVictim, l.s.cl.noVictim = l.noteMetaVictim, l.harness.noVictim
	if err := l.s.recover(&l.ctx, l.disk.Blocks(), disklog.ModeOpen); err != nil {
		l.t.Fatal(err)
	}
	l.s.pump(&l.ctx, &l.out)
	l.take()
	for i := 0; !l.s.Serving() || len(l.queue) > 0; i++ {
		if !l.step() {
			l.idle()
		}
		if i > 2_000_000 || l.s.Err() != nil {
			l.t.Fatalf("seed %d: no recovery: %v", l.seed, l.s.Err())
		}
	}
}

func zzPoolHistory(t *testing.T, seed uint64) *zzLoad {
	r := core.NewRand(seed)
	pick := func(v ...int) int { return v[r.Below(uint64(len(v)))] }
	geo := disklog.Geometry{SegmentBlocks: uint32(pick(64, 128, 256, 1024)), SegmentCount: 0}
	blocks := pick(1<<14, 1<<15, 1<<16)
	if *zzBig {
		geo.SegmentBlocks, blocks = uint32(pick(1024, 4096, 16384)), pick(1<<18, 1<<19)
	}
	geo.SegmentCount = uint32(max(blocks/int(geo.SegmentBlocks), 40))
	cfg := Config{Log: disklog.DefaultConfig().ScaledTo(geo.DiskBlocks() * core.BlockSize)}
	if r.Chance(1, 3) {
		cfg.Log.MaxRecordBytes = uint64(pick(16, 32, 64)) * core.BlockSize
	}
	cfg.CleanFree = pick(0, 0, 4)
	poolBytes := pick(2<<20, 4<<20, 8<<20, 16<<20, 64<<20)
	if min(cfg.Log.MaxRecordBytes, uint64(geo.SegmentBlocks)*core.BlockSize) > 256<<10 {
		poolBytes = max(poolBytes, 6<<20) // the log's own round buffers take 2 MiB
	}
	recovery, cleaning := RecoveryReserve(cfg), CleaningReserve(cfg)
	mk := func() *sim.Pool {
		p := sim.NewPool(poolBytes+recovery+cleaning, 0)
		p.ReserveCleaning(recovery, cleaning)
		return p
	}
	l := &zzLoad{harness: newHarnessWithPool(t, cfg, geo, mk(), sim.DefaultDiskSettings()), r: r, seed: seed, geo: geo, mk: mk, open: map[uint64]zzOp{}, hist: map[[2]int][]zzOp{}, acked: map[[2]int]uint64{}, z: 1000, interval: 2}
	l.light, l.timed, l.merging = true, true, true
	if r.Chance(1, 2) {
		l.late = core.NewRand(seed + 1)
	}
	if r.Chance(1, 2) {
		l.shuffle = core.NewRand(seed + 2)
	}
	room := int(l.s.Room())
	chunks := max(room*pick(35, 50, 65, 75, 85)/100/core.BlocksPerChunk, 1)
	inFlight := pick(4, 64, 1<<20)
	size := pick(1, 4, 16, 64, 250)
	if poolBytes <= 2<<20 {
		// Reads of the check take the ordinary pool.
	size = min(size, 64)
	}
	// Reads of the check take the ordinary pool.
	size = min(size, int(l.s.Log().MaxWriteBlocks()))
	wait(l, l.persist(0, 1, 2, nil))
	flaky, held := r.Chance(1, 3), r.Chance(1, 2)
	faults := 0
	if flaky {
		// A pass that failed to read its victim rests, on main too, and the stall then fails the writes.
		l.inv.Off(invNoSpace)
		l.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, x *core.Rand) bool {
			hit := op.Kind == core.ActDiskRead && uint64(op.IO)&cleanIOBit != 0 && x.Chance(1, 200) && l.s.Serving()
			if hit {
				faults++
			}
			return hit
		}})
	}
	t.Logf("seed %d: geo %+v record %d pool %d MiB reserve %d chunks %d of room %d, in flight %d size %d flaky %v held %v late %v shuffle %v replay %d", seed, geo, cfg.Log.MaxRecordBytes, poolBytes>>20, cleaning>>20, chunks, room, inFlight, size, flaky, held, l.late != nil, l.shuffle != nil, cfg.Log.MaxReplayBytes)
	total := chunks*core.BlocksPerChunk/size + pick(4, 8, 12)*int(geo.DiskBlocks())/size
	if size == 1 {
		total = min(total, 200_000)
	}
	last, fill := l.ctx.Now, chunks*core.BlocksPerChunk/size
	for n := 0; n < total; {
		for n < total && len(l.open) < inFlight {
			c, off, k := (n*size/core.BlocksPerChunk)%chunks, n*size%core.BlocksPerChunk, size
			punch := false
			if n >= fill || size == 1 {
				c, off, k = int(r.Below(uint64(chunks))), int(r.Below(core.BlocksPerChunk)), 1+int(r.Below(uint64(size)))
				punch = r.Chance(1, 12)
				if punch && r.Chance(1, uint64(8*core.BlocksPerChunk/size)) {
					off, k = 0, core.BlocksPerChunk
				}
			}
			k = min(k, core.BlocksPerChunk-off)
			if !l.submit(c, off, k, punch) {
				break
			}
			n++
		}
		if held && r.Chance(1, 100) {
			l.hold(1 + int(r.Below(16)))
		}
		if held && r.Chance(1, 8000) {
			l.decide()
			last = l.ctx.Now
		}
		if !l.step() {
			l.idle()
		}
		if l.answers() > 0 {
			last = l.ctx.Now
		}
		if len(l.open) == 0 && len(l.queue) == 0 && l.ctx.Now-last > 120*second {
			t.Fatalf("NOBUFFER: no write is open, no I/O out, and none gets a buffer: %s", l.state())
		}
		l.peakRes = max(l.peakRes, l.pool.Use().ReserveUsed)
		if l.s.Err() != nil {
			t.Fatalf("seed %d: store stopped: %v", seed, l.s.Err())
		}
		if len(l.open) > 0 && l.ctx.Now-last > 120*second {
			t.Fatalf("HANG: %s", l.state())
		}
		if r.Chance(1, 15000) && l.crashes < 3 && poolBytes >= 16<<20 {
			l.crash()
			l.verify("after a crash")
			last = l.ctx.Now
		}
	}
	l.drain("at the end")
	l.verify("at the end")
	l.decide()
	l.drain("at rest")
	for i := 0; i < 300 && (len(l.s.cl.passes) > 0 || l.s.checkpointing); i++ {
		for l.step() {
		}
		l.idle()
	}
	if err := l.usageErr(); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	if u := l.pool.Use(); u.ReserveUsed != 0 && len(l.s.cl.passes) == 0 && !l.s.checkpointing {
		t.Fatalf("LEAK seed %d: %d buffers, %+v: %s", seed, l.pool.Live(), u, l.state())
	}
	t.Logf("seed %d done: nospace %d failed %d crashes %d faults %d reserve peak %d KiB live %d own %d clean %+v copied %d", seed, l.noSpace, l.failed, l.crashes, faults, l.peakRes>>10, l.pool.Live(), l.own, l.s.CleanStats(), l.s.CleanStats().Copied)
	return l
}

func wait(l *zzLoad, id uint64) {
	for i := 0; i < 100000; i++ {
		if _, ok := l.replies[id]; ok {
			return
		}
		if !l.step() {
			l.idle()
		}
	}
	l.t.Fatal("no answer")
}

// readAgain reads until the pool has a buffer, which a pass may hold the last of.
func (l *zzLoad) readAgain(c core.ChunkID, off, n uint32) []byte {
	from := l.ctx.Now
	for {
		id := l.read(c, off, n)
		for i := 0; ; i++ {
			if _, ok := l.replies[id]; ok {
				break
			}
			if !l.step() {
				l.idle()
			}
			if i > 1_000_000 {
				l.t.Fatalf("HANG read: %s", l.state())
			}
		}
		if rp := l.replies[id]; !errors.Is(rp.Err, core.ErrPoolExhausted) {
			return l.bytesOf(id, off, n)
		}
		if n > core.BlockSize {
			var all []byte
			for at := uint32(0); at < n; at += core.BlockSize {
				all = append(all, l.readAgain(c, off+at, core.BlockSize)...)
			}
			return all
		}
		if l.ctx.Now-from > 200*second {
			l.t.Fatalf("HANG read, no buffer: %s", l.state())
		}
		l.idle()
	}
}

func TestZZPoolHistories(t *testing.T) {
	seeds.Run(t, *zzFirst, *zzN, func(seed uint64) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { zzPoolHistory(t, seed) })
	})
}

func TestZZPoolHistoriesBig(t *testing.T) {
	seeds.Run(t, *zzFirst, 1, func(seed uint64) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { *zzBig = true; zzPoolHistory(t, seed) })
	})
}
