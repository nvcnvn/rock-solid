package chunkstore

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// The share of the cleaner's rate the bucket hands out, by free segments outside the reserve
// against the default clean_free of 16: nothing charged above 8, and from 1 at 8 to 0.5 at none
// in equal steps.
func TestAdmitScaleByFreeSegments(t *testing.T) {
	for _, c := range []struct {
		free    int
		scale   float64
		charged bool
	}{
		{20, 1, false}, {16, 1, false}, {15, 1, false}, {14, 1, false}, {9, 1, false},
		{8, 1, true}, {4, 0.75, true}, {1, 0.5625, true}, {0, 0.5, true}, {-3, 0.5, true},
	} {
		scale, charged := admitScale(c.free, DefaultCleanFree)
		if scale != c.scale || charged != c.charged {
			t.Errorf("%d free: scale %v, charged %v; want %v, %v", c.free, scale, charged, c.scale, c.charged)
		}
	}
	if _, charged := admitScale(0, 0); charged {
		t.Error("a store whose cleaner runs only for waiting items charges writes")
	}
}

const second = admitWindow

// A cleaner that freed 2 segments of 64 MiB while its copies, checkpoints and merges took 1.5
// segments' worth in [0, 1 s) refills the bucket from 1 s at 32 MiB/s at 8 free segments and 24 MiB/s at 4, up to a window's worth. A
// write takes the bucket into debt, and the bucket says when it holds a token again. Each later
// window's rate is the mean of the last rate and what the window measured, so one that freed
// nothing halves the rate and what the bucket holds; a first window that freed nothing leaves no
// rate, and a bucket in debt then waits for the window's end.
func TestTheBucketRefillsAtTheCleanersNetRate(t *testing.T) {
	const seg = 16384
	mib := func(blocks float64) float64 { return blocks * core.BlockSize / (1 << 20) }
	var b bucket
	b.tick(0, 0, 0, 1, true)
	b.tick(second/2, seg, seg/2, 1, true)
	if b.measured || b.tokens != 0 {
		t.Fatalf("half a window measured %v and refilled %v tokens", b.measured, b.tokens)
	}
	b.tick(second, 2*seg, 3*seg/2, 1, true)
	if got := mib(b.rate * float64(second)); !b.measured || got != 32 || b.tokens != 0 {
		t.Fatalf("the first window measured %v MiB/s, measured %v, and refilled %v", got, b.measured, b.tokens)
	}
	b.tick(second+second/4, 2*seg, 3*seg/2, 1, true)
	if got := mib(b.tokens); got != 8 {
		t.Fatalf("a quarter second at 8 free segments refilled %v MiB", got)
	}
	b.tick(second+second/2, 2*seg, 3*seg/2, 0.75, true)
	if got := mib(b.tokens); got != 8+6 {
		t.Fatalf("a quarter second more at 4 free segments refilled %v MiB in all", got-8)
	}
	b.tokens -= 18 << 20 / core.BlockSize
	if at := b.refilled(1); at != b.filledAt+second/8+1 {
		t.Fatalf("a bucket 4 MiB in debt refills %d after its last fill, not an eighth of a second", at-b.filledAt)
	}
	b.tick(2*second, 4*seg, 3*seg, 1, true)
	b.tick(3*second, 6*seg, 9*seg/2, 1, true)
	if got := mib(b.tokens); got != 32 {
		t.Fatalf("the bucket holds %v MiB, not a window's 32", got)
	}
	b.tick(4*second, 6*seg, 9*seg/2, 1, true)
	b.tick(4*second+1, 6*seg, 9*seg/2, 1, true)
	if rate, tokens := mib(b.rate*float64(second)), mib(b.tokens); rate != 16 || tokens != 16 {
		t.Fatalf("a window that freed nothing left the rate at %v MiB/s and the bucket %v MiB, not half of 32", rate, tokens)
	}
	var c bucket
	c.tick(0, 0, 0, 1, true)
	c.tick(second, 0, 0, 1, true)
	c.tokens--
	if at := c.refilled(1); c.rate != 0 || at != c.windowAt+second {
		t.Fatalf("a bucket in debt at no rate refills at %d, not at the window's end %d", at, c.windowAt+second)
	}
}

// A window that only spends carries its deficit into the next: a victim 90% live whose copies span
// two windows nets the second a tenth of a segment, 100 blocks, not the whole segment less only
// its own copies, 550, and the rate is the mean of that and the first window's 0. A window in
// which the cleaner stopped, with clean_free segments free, carries nothing, so what merges spend
// meanwhile does not starve its next pass: after it halves the rate to 25, a freed segment of
// 1,000 blocks measures (25 + 1,000) / 2.
func TestTheBucketCarriesAWindowsDeficitWhileTheCleanerRuns(t *testing.T) {
	const seg = 1000
	var b bucket
	b.tick(0, 0, 0, 1, true)
	b.tick(second, 0, 450, 1, true)
	b.tick(2*second, seg, 900, 1, true)
	if want := 50 / float64(second); b.rate != want {
		t.Fatalf("a victim copied across two windows measured %v blocks/s, want %v", b.rate*float64(second), want*float64(second))
	}
	b.tick(3*second, seg, 1350, 1, false)
	b.tick(4*second, 2*seg, 1350, 1, true)
	if want := (25 + seg) / 2.0 / float64(second); b.rate != want {
		t.Fatalf("a deficit spent while the cleaner stopped cut the next window to %v blocks/s, want %v", b.rate*float64(second), want*float64(second))
	}
}

// slowedStore is a store on the small disk, its cleaner off, written until free segments are left
// outside the reserve; clean_free then goes to 16 and the bucket starts afresh, as after a
// restart, and a read starts passes whose jobs the harness holds, so the cleaner frees nothing
// more, and the bucket's first window measures that, leaving it no rate but the floor's.
func slowedStore(t testing.TB, free int) *harness {
	h := primed(t)
	r := core.NewRand(31)
	for h.freeEmpty(); h.s.Log().FreeOutsideReserve() > free; h.freeEmpty() {
		overwrite(h, r, []core.ChunkID{chunk(1), chunk(2)}, 64)
	}
	h.hold = true
	h.s.cfg.CleanFree = DefaultCleanFree
	h.s.adm.bucket = bucket{}
	h.s.cl.tried = false
	h.read(chunk(1), 0, 1)
	h.settle()
	for range 2 {
		h.tick(second)
		h.read(chunk(1), 0, 1)
		h.settle()
	}
	if f := h.s.Log().FreeOutsideReserve(); f != free || len(h.s.cl.passes) == 0 || len(h.held) == 0 || !h.s.adm.measured || h.s.adm.rate != 0 {
		t.Fatalf("%d free, passes %d, held jobs %d, measured %v at %v", f, len(h.s.cl.passes), len(h.held), h.s.adm.measured, h.s.adm.rate)
	}
	return h
}

// With the cleaner freeing nothing, chunk writes wait in the store, holding their buffers, in
// the order the bucket refused them, while a punch goes out and the timer is armed for the
// window's end. Once the cleaner frees a victim, the next window's rate refills the bucket and the
// writes go out in order as their tokens come, within a window of that rate, the free segments
// still at 8 or fewer.
func TestASlowedDiskHoldsChunkWritesUntilTheCleanerFrees(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 2)
	free := h.s.Log().FreeOutsideReserve()
	a := h.write(chunk(3), 0, fill(2*core.BlockSize, 'a'), 0)
	b := h.write(chunk(4), 0, fill(core.BlockSize, 'b'), 0)
	p := h.punch(chunk(1), 0, core.BlockSize, 0)
	h.settle()
	if _, ok := h.replies[a]; ok || h.s.Admitting() || len(h.s.adm.held)-h.s.adm.heldHead != 2 {
		t.Fatalf("at %d free segments and no rate, the writes went out: held %v", free, h.s.adm.held[h.s.adm.heldHead:])
	}
	for _, ci := range h.s.adm.held[h.s.adm.heldHead:] {
		if o := &h.s.ops[h.s.chunks[ci].waiting[0]]; o.req.Buf == core.NoBuf {
			t.Fatalf("held write %d gave up its buffer", o.req.ID)
		}
	}
	h.ok(p)
	if h.admitAt != h.s.adm.windowAt+second {
		t.Fatalf("the admit timer is at %d, not at the window's end %d", h.admitAt, h.s.adm.windowAt+second)
	}
	freed := h.s.CleanStats().Freed
	h.runClean(0)
	h.settle()
	if h.s.CleanStats().Freed == freed {
		t.Fatal("the job run freed nothing")
	}
	start, recovered := h.ctx.Now, h.s.adm.windowAt+second
	for i := 0; !h.s.Admitting(); i++ {
		if i == 100 || h.admitAt == 0 {
			t.Fatalf("the bucket still holds %v after %d timers, at rate %v", h.s.adm.held[h.s.adm.heldHead:], i, h.s.adm.rate)
		}
		h.advance(h.admitAt - h.ctx.Now)
	}
	if f := h.s.Log().FreeOutsideReserve(); f > 8 || h.ctx.Now < start+second/2 || h.ctx.Now > recovered+second {
		t.Fatalf("the writes went out %d µs after the cleaner freed, with %d free segments", h.ctx.Now-start, f)
	}
	h.ok(a)
	h.ok(b)
	if ia, ib := slices.Index(h.order, a), slices.Index(h.order, b); ia > ib {
		t.Fatalf("the held writes were answered out of order: %d at %d, %d at %d", a, ia, b, ib)
	}
	if got := h.readNow(chunk(3), 0, 2*core.BlockSize); string(got) != string(fill(2*core.BlockSize, 'a')) {
		t.Fatal("the held write did not read back")
	}
}

// With 5 segments free outside the reserve and a cleaner whose every pass is held, freeing nothing,
// the bucket refills at the floor, 3 segments of 16 blocks over 16 windows: 8 one-block
// writes all go out, each within the time its share of that rate takes, and 2 segments stay free.
func TestASlowedDiskAdmitsWritesAtTheFloorWhileSegmentsAreFree(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 5)
	scale, _ := admitScale(5, DefaultCleanFree)
	per := core.Tick(1 / (admitFloor(5, cleanGeo.SegmentBlocks) * scale))
	start := h.ctx.Now
	for i := range 8 {
		id := h.write(chunk(uint32(3+i)), 0, fill(core.BlockSize, 'a'), 0)
		h.settle()
		for k := 0; !h.s.Admitting(); k++ {
			if k == 100 || h.admitAt == 0 {
				t.Fatalf("write %d still held after %d timers at rate %v", i, k, h.s.adm.rate)
			}
			h.advance(h.admitAt - h.ctx.Now)
		}
		h.ok(id)
	}
	if took, f := h.ctx.Now-start, h.s.Log().FreeOutsideReserve(); took > 8*per+admitWindow || f < 2 {
		t.Fatalf("8 writes took %d µs at %d µs a block, leaving %d free segments", took, per, f)
	}
}

// heldThrough reports whether the store still holds a chunk write after n admit timers, and how
// many fired before it took writes again.
func heldThrough(h *harness, n int) (timers int, held bool) {
	for k := range n {
		if h.s.Admitting() {
			return k, false
		}
		if h.admitAt == 0 {
			h.t.Fatalf("a write is held with no admit timer armed")
		}
		h.advance(h.admitAt - h.ctx.Now)
	}
	return n, !h.s.Admitting()
}

// With 3 segments free outside the reserve and a cleaner that frees nothing, the floor hands out
// one segment over 16 windows, so a write of 3 segments' blocks waits rather than spending all
// three on its first token: through 100 admit timers, one a window, 2 or more segments stay free.
func TestTheFloorHoldsAWriteLargerThanItsStock(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 3)
	// A write partly logged while it waits for room counts live before the index refers to it,
	// which the harness's usage, pools and reads checks don't allow for; the store's own
	// CheckUsage still runs below.
	h.inv.Off(invUsage)
	h.inv.Off(invPools)
	h.inv.Off(invReads)
	n := 3 * cleanGeo.SegmentBlocks
	h.write(chunk(3), 0, fill(int(n)*core.BlockSize, 'a'), 0)
	h.settle()
	start := h.ctx.Now
	if _, held := heldThrough(h, 100); held && h.ctx.Now-start < 90*admitWindow {
		t.Fatalf("100 admit timers fired within %d µs: the timer spins", h.ctx.Now-start)
	}
	h.settle()
	if err := h.s.CheckUsage(); err != nil {
		t.Fatal(err)
	}
	if f := h.s.Log().FreeOutsideReserve(); f < 2 {
		t.Fatalf("a %d-block write went out on the floor at 3 free with the cleaner freeing nothing, leaving %d free outside the reserve", n, f)
	}
}

// With a cleaner that never frees, one-block writes on fresh chunks from 5 free go out on the floor
// until 2 segments are left, then a write is held, unanswered and not failed, its timer firing about
// once a window rather than spinning.
func TestWritesAreHeldAtTwoFreeWithACleanerThatNeverFrees(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 5)
	for i := 0; ; i++ {
		if i == 2000 {
			t.Fatalf("2000 one-block writes went out with the cleaner freeing nothing, %d free", h.s.Log().FreeOutsideReserve())
		}
		id := h.write(chunk(uint32(3+i)), 0, fill(core.BlockSize, 'a'), 0)
		h.settle()
		at := h.ctx.Now
		if _, held := heldThrough(h, 30); held {
			if f, took := h.s.Log().FreeOutsideReserve(), h.ctx.Now-at; f != 2 || took < 25*admitWindow {
				t.Fatalf("write %d held at %d free, want 2, through 30 timers in %d µs", i, f, took)
			}
			if _, ok := h.replies[id]; ok {
				t.Fatal("the held write was answered")
			}
			return
		}
		h.ok(id)
		if f := h.s.Log().FreeOutsideReserve(); f < 2 {
			t.Fatalf("write %d left %d free outside the reserve", i, f)
		}
	}
}

// A held write waits while the cleaner can still free space: when its only pass ends having freed,
// the write stays held until the cleaner starts the next at the store's next call. Once the
// cleaner has no pass and has found no victim at this LSN, nothing will free space for the write,
// so it goes to the log, whose wait and NoSpace decide it.
func TestAHeldWriteWaitsOnlyWhileTheCleanerCanFree(t *testing.T) {
	t.Parallel()
	h := slowedStore(t, 2)
	a := h.write(chunk(3), 0, fill(core.BlockSize, 'a'), 0)
	h.settle()
	if h.s.Admitting() {
		t.Fatal("the write was not held")
	}
	for _, j := range h.held {
		freePieces(&h.ctx, j.pieces)
	}
	h.held = nil
	h.s.resetCleaner(&h.ctx)
	h.s.admitHeld(&h.ctx, &h.out)
	h.take()
	if h.s.Admitting() {
		t.Fatal("the write went out uncharged as the cleaner's only pass ended")
	}
	h.s.rest()
	h.advance(second)
	h.ok(a)
}

// A held write that leaves without being admitted, cancelled as its PG's interval ends or refused
// once an earlier version of its chunk failed, takes its chunk off the held queue while the chunk
// still has a pending punch: the store takes chunk writes again, and with admission off another
// chunk's write is not held behind it.
func TestAHeldWriteThatLeavesUnadmittedFreesTheQueue(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		leave func(h *harness, c core.ChunkID, w uint64)
		err   error
	}{
		{"cancelled", func(h *harness, c core.ChunkID, w uint64) {
			if !h.s.Cancel(&h.ctx, testPool, c, w, &h.out) {
				t.Fatal("the cancel found no write")
			}
		}, ErrDropped},
		{"earlier version failed", func(h *harness, c core.ChunkID, _ uint64) {
			h.s.memberFailed(&op{chunk: h.s.chunkOf[PoolChunk{testPool, c}], req: Request{Pool: testPool, Version: h.s.chunks[h.s.chunkOf[PoolChunk{testPool, c}]].version + 1}})
			h.s.admitHeld(&h.ctx, &h.out)
		}, ErrVersion},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := slowedStore(t, 2)
			h.punch(chunk(1), 0, core.BlockSize, 0)
			ci := h.s.chunkOf[PoolChunk{testPool, chunk(1)}]
			w := h.memberWrite(chunk(1), 0, 1, h.s.chunks[ci].version+2, 'a')
			if h.s.Admitting() || len(h.s.chunks[ci].pending) == 0 {
				t.Fatalf("setup: admitting %v with %d pending", h.s.Admitting(), len(h.s.chunks[ci].pending))
			}
			c.leave(h, chunk(1), w)
			h.take()
			if err := h.reply(w).Err; !errors.Is(err, c.err) {
				t.Fatalf("the held write ended with %v, want %v", err, c.err)
			}
			if err := heldErr(h.s); err != nil || !h.s.Admitting() {
				t.Fatalf("the write left, but the held queue still holds %v: %v", h.s.adm.held[h.s.adm.heldHead:], err)
			}
			h.s.plant.noAdmission = true
			h.write(chunk(4), 0, fill(core.BlockSize, 'b'), 0)
			if !h.s.Admitting() {
				t.Fatalf("with admission off, a write is held behind %v", h.s.adm.held[h.s.adm.heldHead:])
			}
			h.settle()
		})
	}
}

// BenchmarkBucketTick measures the bucket's refill and window close that every chunk write runs
// while admission charges it.
func BenchmarkBucketTick(b *testing.B) {
	b.ReportAllocs()
	var k bucket
	var now core.Tick
	for i := range b.N {
		now += 1_000
		k.tick(now, uint64(i)*16, uint64(i)*15, 0.75, true)
		k.tokens -= 4
	}
}

// BenchmarkAdmitWrite measures admitWrite in the slow-down band while the bucket charges a write
// and while it holds one and then admits it from the held queue.
func BenchmarkAdmitWrite(b *testing.B) {
	h := slowedStore(b, 2)
	h.s.adm.rate = 1
	ci := h.s.chunkOf[PoolChunk{testPool, chunk(1)}]
	o := &op{kind: opWrite, chunk: ci, req: Request{Pool: testPool, Len: core.BlockSize}}
	if _, charged := h.s.charging(h.ctx.Now); !charged {
		b.Fatal("the bucket does not charge")
	}
	b.Run("charging", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			h.s.adm.tokens = 1
			if !h.s.admitWrite(&h.ctx, ci, o) {
				b.Fatal("the write was held")
			}
		}
	})
	b.Run("holding", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			h.s.adm.tokens = 0
			if h.s.admitWrite(&h.ctx, ci, o) {
				b.Fatal("the write was not held")
			}
			h.s.adm.tokens = 1
			if !h.s.admitWrite(&h.ctx, ci, o) {
				b.Fatal("the held write was not admitted")
			}
		}
	})
}

// Every kind of message says here what its data takes from a storage loop's pool. One left at UseAny is limited by nothing, so a new kind that
// carries a write must say so, or enough of them take the room reads need.
func TestEveryMessageKindHasItsUseOfThePool(t *testing.T) {
	uses := map[Kind]core.BufUse{
		KindWrite:        core.UseWrite,
		KindReplicaWrite: core.UseCopy,
		// The merged edges, two blocks at most.
		KindReplicaPunch: core.UseAny,
		// Its image comes from the reserve.
		KindRecover: core.UseAny,
		// Answers of what a disk holds, and reads' own.
		KindReadReply: core.UseAny, KindReport: core.UseAny, KindPeerReply: core.UseAny, KindPersist: core.UseAny,
		// No data, or none but a frame too long to go inline.
		KindHello: core.UseAny, KindPunch: core.UseAny, KindAck: core.UseAny, KindReply: core.UseAny, KindRead: core.UseAny,
		KindLeaseRequest: core.UseAny, KindGrant: core.UseAny, KindHeartbeat: core.UseAny, KindMemberTimeout: core.UseAny,
		KindProbe: core.UseAny, KindProbeReply: core.UseAny, KindPeer: core.UseAny, KindPersistAck: core.UseAny, KindRecoverRead: core.UseAny,
	}
	for k := KindHello; k < kindEnd; k++ {
		if want, ok := uses[k]; !ok {
			t.Errorf("message kind %d has no use of the pool here: does it carry a write?", k)
		} else if got := MsgUse(appendHead(nil, k, 1)); got != want {
			t.Errorf("the data of message kind %d is taken for use %d, want %d", k, got, want)
		}
	}
}
