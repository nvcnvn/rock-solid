package chunkstore

import (
	"bytes"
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
	return &poolLoad{harness: h, r: core.NewRand(7), chunks: chunks, blocks: blocks, inFlight: inFlight, open: map[uint64]bool{}}
}

func (l *poolLoad) send(c, off int) bool {
	if len(l.open) == l.inFlight {
		return false
	}
	buf, err := l.pool.Alloc(l.blocks * core.BlockSize)
	if err != nil {
		return false
	}
	b := l.pool.Bytes(buf)
	for i := range b {
		b[i] = byte(c + 1)
	}
	id := l.id()
	l.open[id] = true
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
			// The log keeps its rounds' own and its 16 second looks'.
			if u := l.pool.Use(); u.Live != 3+16 {
				t.Fatalf("the store at rest holds more than 19 buffers: %+v", u)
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
