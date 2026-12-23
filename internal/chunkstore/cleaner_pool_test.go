package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// poolLoad is clients that overwrite chunks at random with writes of blocks blocks, each write sent as
// soon as the pool has a buffer for it, as the TCP driver reads a held connection, up to inFlight at once.
type poolLoad struct {
	*harness
	r        *core.Rand
	chunks   int
	blocks   int
	inFlight int
	open     map[uint64]bool
	// share is the writes' of the pool, as on a storage loop (WriteShare), which then sends each to two members
	// from a buffer copies holds until it is answered; 0 for no bound and no copies.
	share  int
	copies map[uint64]core.IOBuf
	// peak is the most of the pool, in bytes, the store held beside the writes.
	peak int
}

func newPoolLoad(t *testing.T, geo disklog.Geometry, pool, chunks, blocks, inFlight int) *poolLoad {
	cfg := Config{Log: disklog.DefaultConfig().ScaledTo(geo.DiskBlocks() * core.BlockSize)}
	if geo.SegmentCount < 64 {
		cfg.CleanFree = 4
	}
	recovery, cleaning := RecoveryReserve(cfg), CleaningReserve(cfg)
	p := sim.NewPool(pool+recovery+cleaning, 0)
	p.ReserveCleaning(recovery, cleaning)
	h := newHarnessWithPool(t, cfg, geo, p, sim.DefaultDiskSettings())
	h.light, h.timed, h.merging = true, true, true
	return &poolLoad{harness: h, r: core.NewRand(7), chunks: chunks, blocks: blocks, inFlight: inFlight, open: map[uint64]bool{}, copies: map[uint64]core.IOBuf{}}
}

func (l *poolLoad) send(c, off int) bool {
	if len(l.open) == l.inFlight || l.pool.Available() < l.blocks*core.BlockSize {
		return false
	}
	alloc := l.pool.Alloc
	if l.share > 0 {
		alloc = func(n int) (core.IOBuf, error) { return l.pool.AllocShare(n, l.share) }
	}
	buf, err := alloc(l.blocks * core.BlockSize)
	if err != nil {
		return false
	}
	b := l.pool.Bytes(buf)
	for i := range b {
		b[i] = byte(c + 1)
	}
	id := l.id()
	l.open[id] = true
	if l.share > 0 {
		if l.copies[id], err = l.pool.Alloc(2 * l.blocks * core.BlockSize); err != nil {
			l.t.Fatalf("no buffer for the copies of a write beside %d others: %v", len(l.open), err)
		}
	}
	l.s.Write(&l.ctx, Request{ID: id, Pool: testPool, Chunk: chunk(uint32(c)), Off: uint32(off * core.BlockSize), Len: uint32(len(b)), Buf: buf}, &l.out)
	l.take()
	return true
}

// run writes every chunk once and then blocks more in all, and fails once no write was answered for a minute.
func (l *poolLoad) run(blocks int) {
	l.t.Helper()
	per := core.BlocksPerChunk / l.blocks
	fill, answered := l.chunks*per, l.ctx.Now
	for n, end := 0, fill+blocks/l.blocks; n < end || len(l.open) > 0; {
		for n < end {
			c, at := n/per, n%per
			if n >= fill {
				c, at = int(l.r.Below(uint64(l.chunks))), int(l.r.Below(uint64(per)))
			}
			if !l.send(c, at*l.blocks) {
				break
			}
			n++
		}
		if !l.step() {
			l.tick(second / 10)
			l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
			l.take()
		}
		l.peak = max(l.peak, l.pool.Used()-len(l.open)*l.blocks*core.BlockSize)
		for id := range l.open {
			if rp, ok := l.replies[id]; ok {
				if rp.Err != nil {
					l.t.Fatalf("write %d: %v", id, rp.Err)
				}
				delete(l.open, id)
				answered = l.ctx.Now
			}
		}
		if l.ctx.Now-answered > 60*second {
			l.t.Fatalf("%d writes unanswered for a minute with %d segments free, %d outside the reserve, and %d bytes of the pool: %+v",
				len(l.open), l.s.Log().FreeSegments(), l.s.Log().FreeOutsideReserve(), l.pool.Available(), l.s.CleanStats())
		}
	}
	l.settle()
	const step = 64 * core.BlockSize
	for at := 0; at < l.chunks*core.ChunkSize; at += step {
		c := at / core.ChunkSize
		if got := l.readNow(chunk(uint32(c)), uint32(at%core.ChunkSize), step); !bytes.Equal(got, bytes.Repeat([]byte{byte(c + 1)}, step)) {
			l.t.Fatalf("chunk %d reads back wrong at %d", c, at%core.ChunkSize)
		}
	}
}

// Writes that wait for the log hold every buffer of the pool, as those of many clients do, and each
// buffer freed goes to the next write. The checkpoint the held writes wait for, on a disk with most
// segments free, and the cleaner whose room they wait for, on one near full, still find buffers.
func TestWritesHoldingEveryBufferLeaveSomeToTheWorkThatFreesTheLog(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name            string
		chunks, rewrite int
	}{{"a checkpoint", 4, 1 << 15}, {"the cleaner", 26, 1 << 16}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			newPoolLoad(t, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1024}, 16<<20, c.chunks, 16, 1<<20).run(c.rewrite)
		})
	}
}

// More writes in flight than the pool holds leave a client's read its buffer: they stop at their share of the pool.
func TestReadsFindBuffersBesideMoreWritesThanThePoolHolds(t *testing.T) {
	t.Parallel()
	const pool = 16 << 20
	l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1024}, pool, 14, 16, 1<<20)
	frame := appendHead(nil, KindWrite, 1)
	l.share = WriteShare(frame, pool)
	reads, answered, next := map[uint64]bool{}, 0, core.Tick(0)
	for n := 0; n < 1<<13 || len(reads) > 0; {
		for n < 1<<13 && l.send(int(l.r.Below(14)), int(l.r.Below(64))*16) {
			n++
		}
		if n < 1<<13 && l.ctx.Now >= next {
			next = l.ctx.Now + 5_000
			reads[l.read(chunk(uint32(l.r.Below(14))), 0, core.BlockSize)] = true
		}
		if !l.step() {
			l.tick(second / 10)
			l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
			l.take()
		}
		for id := range l.open {
			if _, ok := l.replies[id]; ok {
				l.pool.Free(l.copies[id])
				delete(l.open, id)
			}
		}
		for id := range reads {
			if rp, ok := l.replies[id]; ok {
				if rp.Err != nil {
					t.Fatalf("a read beside %d writes, with %d bytes of the pool free: %v", len(l.open), l.pool.Available(), rp.Err)
				}
				l.pool.Free(rp.Buf)
				delete(reads, id)
				answered++
			}
		}
	}
	if answered < 100 {
		t.Fatalf("%d reads", answered)
	}
}

// On a disk of large segments a victim holds as many live blocks as the loop's pool, or more, and two passes
// run at once. Neither waits for the buffers the other holds, whether the writes take few or all the
// rest, and together they hold a batch and a record each, at most, and leave the writes most of a pool of the usual size.
func TestTwoPassesOverLargeVictimsShareThePool(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name            string
		geo             disklog.Geometry
		pool, inFlight  int
		chunks, rewrite int
	}{
		{"few writes", disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 64}, 16 << 20, 8, 150, 1 << 17},
		{"writes in every buffer", disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 64}, 16 << 20, 1 << 20, 150, 1 << 17},
		{"a usual pool", disklog.Geometry{SegmentBlocks: 8192, SegmentCount: 32}, 64 << 20, 8, 110, 1 << 16},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			l := newPoolLoad(t, c.geo, c.pool, c.chunks, 64, c.inFlight)
			l.run(c.rewrite)
			if s := l.s.CleanStats(); s.PeakPasses != 2 || s.Freed == 0 {
				t.Fatalf("the cleaner ran %+v", s)
			}
			if most := 24 << 20; l.peak > most {
				t.Fatalf("the store held %d MiB of the pool beside the writes, more than %d", l.peak>>20, most>>20)
			}
		})
	}
}

// A pass whose read fails, or reads a damaged block, in its victim's first batch or a later one gives its
// buffers back and ends, and the cleaner goes on with other victims.
func TestAPassThatFailsGivesItsBuffersBack(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		effect sim.FaultEffect
		later  bool
	}{{"a failed read", sim.FailIO, false}, {"a failed read in a later batch", sim.FailIO, true},
		{"a damaged block", sim.DamageRead, false}, {"a damaged block in a later batch", sim.DamageRead, true}} {
		t.Run(c.name, func(t *testing.T) {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 4096, SegmentCount: 32}, 64<<20, 55, 64, 8)
			hit, freed := false, 0
			l.disk.Inject(sim.Fault{Effect: c.effect, When: func(op sim.DiskOp, _ *core.Rand) bool {
				if hit || op.Kind != core.ActDiskRead || op.IO&cleanIOBit == 0 || op.IO&relogIOBit != 0 {
					return false
				}
				rd := l.s.cl.reads[op.IO&^cleanIOBit]
				hit, freed = rd.piece >= 0 && rd.pass.job.copied > 0 == c.later, l.s.CleanStats().Freed
				return hit
			}})
			l.run(1 << 15)
			if s := l.s.CleanStats(); !hit || s.Freed == freed || s.Quarantined > 0 != (c.effect == sim.DamageRead) {
				t.Fatalf("a read failed: %v, and the cleaner, having freed %d segments, ran %+v", hit, freed, s)
			}
			// The log keeps its rounds' own.
			if u := l.pool.Use(); u.Live != 3 {
				t.Fatalf("the store at rest holds more than 3 buffers: %+v", u)
			}
		})
	}
}

// The cleaning reserve leaves room for a record, the most a pass reads at once, wherever two checkpoint pieces lie in it.
func TestTheCleaningReserveHoldsARecordBesideTwoPieces(t *testing.T) {
	t.Parallel()
	cfg := Config{Log: disklog.DefaultConfig()}
	record, reserve := int(cfg.Log.MaxRecordBytes)/core.BlockSize, CleaningReserve(cfg)/core.BlockSize
	for a := 0; a <= reserve-2*record; a++ {
		for b := a + record; b <= reserve-record; b++ {
			if max(a, b-a-record, reserve-b-record) < record {
				t.Fatalf("pieces at blocks %d and %d of the %d leave no run of %d", a, b, reserve, record)
			}
		}
	}
}

// A disk that fails every other read of its cleaner, or all from some point on, neither leaves a write without an
// answer nor has the cleaner read without end: a pass that freed nothing rests it.
func TestACleanerOnADiskThatFailsManyReadsStops(t *testing.T) {
	for _, every := range []int{2, 3, 1} {
		t.Run(fmt.Sprintf("one read in %d", every), func(t *testing.T) {
			l := newPoolLoad(t, disklog.Geometry{SegmentBlocks: 64, SegmentCount: 1024}, 16<<20, 26, 16, 1<<20)
			l.run(1 << 14)
			l.s.plant.noAdmission = true
			reads, failed := 0, 0
			l.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
				if op.Kind != core.ActDiskRead || op.IO&cleanIOBit == 0 || op.IO&relogIOBit != 0 {
					return false
				}
				if reads++; reads%every == 0 {
					failed++
					return true
				}
				return false
			}})
			before, start := l.s.CleanStats(), l.ctx.Now
			sent, ok, refused, last := 0, 0, 0, l.ctx.Now
			for sent < 1<<13 || len(l.open) > 0 {
				for sent < 1<<13 && l.send(int(l.r.Below(26)), int(l.r.Below(64))*16) {
					sent++
				}
				if !l.step() {
					l.tick(second / 10)
					l.s.OnEvent(&l.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &l.out)
					l.take()
				}
				for id := range l.open {
					if rp, done := l.replies[id]; done {
						if last = l.ctx.Now; rp.Err == nil {
							ok++
						} else {
							refused++
						}
						delete(l.open, id)
					}
				}
				if l.ctx.Now-last > 60*second {
					t.Fatalf("%d writes unanswered for a minute", len(l.open))
				}
			}
			after := l.s.CleanStats()
			t.Logf("%d writes OK, %d refused in %d ms; %d reads of the cleaner, %d failed, %d passes", ok, refused, (l.ctx.Now-start)/1000, reads, failed, after.Passes-before.Passes)
			// With no write left it comes to rest, once it has its stock of free segments or gave up.
			for was := -1; was != reads; {
				was = reads
				for range 200 {
					if !l.step() {
						l.tick(second / 10)
					}
				}
				if l.ctx.Now-last > 600*second {
					t.Fatalf("the cleaner still reads 10 minutes after the last write, %d times in all", reads)
				}
			}
		})
	}
}
