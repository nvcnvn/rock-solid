package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A client sends PG 0's primary a write tagged 1,000 epochs and intervals past the newest table, which
// no table ever reaches, and a write tagged with the next table, which the authority publishes soon
// after: the second is answered OK under that table, and the first is refused within parkFor and a
// retry, its pool buffer given back.
func TestAWriteParkedOnAnEpochNoTableReachesIsRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	pr := c.primary(pg0)
	f := c.pgFields(pg0)
	forged := c.update(PGFields{Epoch: f.Epoch + 1000, PG: pg0, Interval: f.Interval + 1000}, chunkIn(pg0, 4, 0), 0, []byte{1}, 0, nil)
	next := c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Interval++
	})
	legal := c.update(PGFields{Epoch: next.Epoch, PG: pg0, Interval: f.Interval + 1}, chunkIn(pg0, 4, 1), 0, []byte{2}, 0, nil)
	c.settle()
	if _, ok := c.cl.replies[legal]; ok {
		t.Fatal("a write tagged with a table the primary lacks was answered before it had that table")
	}
	c.publish(next, true)
	c.settle()
	if rp := c.reply(legal); rp.Status != StatusOK {
		t.Fatalf("the write tagged with the next table, once the primary had it: %+v", rp)
	}
	pool := c.s.Node(uint32(pr)).Pool()
	live := pool.Live()
	c.runFor(parkFor + RetryAfter)
	if rp := c.reply(forged); rp.Status != StatusRefused {
		t.Fatalf("the write tagged with an epoch no table reaches: %+v", rp)
	}
	if n := len(c.reps[pr].parked); n != 0 || pool.Live() >= live {
		t.Fatalf("%d messages still parked, %d buffers live after the refusal, %d before", n, pool.Live(), live)
	}
}

func TestWritesWaitingForATableAreCapped(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	f := c.pgFields(pg0)
	f.Epoch, f.Interval = f.Epoch+1000, f.Interval+1000
	var ws []core.RequestID
	for i := range uint32(maxTableWaits + 1) {
		ws = append(ws, c.update(f, chunkIn(pg0, 4, i), 0, []byte{1}, 0, nil))
	}
	c.settle()
	for i, w := range ws {
		if rp, ok := c.cl.replies[w]; ok != (i == maxTableWaits) || ok && rp.Status != StatusRefused {
			t.Fatalf("write %d tagged with an epoch no table reaches: answered %v %+v", i, ok, rp)
		}
	}
}

// A client sends a forged write again every second under its request ID: the copies keep the first
// copy's start, so it is refused within parkFor and a retry.
func TestAForgedWriteSentAgainIsStillRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	f := c.pgFields(pg0)
	tag := PGFields{Epoch: f.Epoch + 1000, PG: pg0, Interval: f.Interval + 1000}
	ch := chunkIn(pg0, 4, 0)
	w := c.update(tag, ch, 0, []byte{1}, 0, nil)
	refused := false
	for range int((parkFor + 2*RetryAfter) / RetryAfter) {
		c.runFor(RetryAfter)
		if rp, ok := c.cl.replies[w]; ok {
			refused = refused || rp.Status == StatusRefused
			delete(c.cl.replies, w)
		}
		c.update(tag, ch, 0, []byte{1}, 0, func(u *Update) { u.ID = w })
	}
	if !refused {
		t.Fatal("a forged write sent again every second was never refused")
	}
}

// A member write tagged with an epoch no table reaches is dropped once it waited parkFor, never
// refused: a member's refusal fails the primary's version.
func TestAForgedMemberWriteIsDroppedNotRefused(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	_, e := c.table.entry(pg0)
	m := c.node(e.Members[1].Disk)
	pool := c.s.Node(uint32(m)).Pool()
	live := pool.Live()
	w := c.replicaWrite(m, chunkIn(pg0, 4, 0), MakeVersion(1, 1), func(u *Update) {
		u.PG.Epoch, u.PG.Interval = u.PG.Epoch+1000, u.PG.Interval+1000
	})
	c.settle()
	if len(c.reps[m].parked) != 1 {
		t.Fatalf("the member parked %d messages", len(c.reps[m].parked))
	}
	c.runFor(parkFor + 2*RetryAfter)
	if rp, ok := c.cl.replies[w]; ok {
		t.Fatalf("the member answered a forged member write: %+v", rp)
	}
	if n := len(c.reps[m].parked); n != 0 || pool.Live() > live {
		t.Fatalf("%d parked, %d buffers live, %d before", n, pool.Live(), live)
	}
}

// Forged writes, halving in size from a whole chunk, park at a primary until it parks no more: a
// legal write to another PG it leads is still answered.
func TestForgedWritesBelowTheCountCapDoNotFillThePool(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	pr := c.primary(pg0)
	f := c.pgFields(pg0)
	tag := PGFields{Epoch: f.Epoch + 1000, PG: pg0, Interval: f.Interval + 1000}
	pool := c.s.Node(uint32(pr)).Pool()
	n := uint32(0)
	for size := core.ChunkSize; size >= core.BlockSize; size /= 2 {
		for before := -1; len(c.reps[pr].parked) > before && len(c.reps[pr].parked) < maxTableWaits; n++ {
			before = len(c.reps[pr].parked)
			w := c.update(tag, chunkIn(pg0, 4, n), 0, make([]byte, size), 0, nil)
			c.settle()
			c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
				if b, ok := c.cl.sent[w]; ok {
					ctx.Pool.Free(b)
					delete(c.cl.sent, w)
				}
				return acts
			})
		}
	}
	pg3 := core.PGID{Pool: testPool, Index: 3}
	legal := c.write(pg3, chunkIn(pg3, 4, 0), 0, []byte{9})
	c.runFor(RetryAfter)
	if _, ok := c.cl.replies[legal]; !ok {
		t.Fatalf("%d forged writes parked (cap %d), %d buffers live on the primary: a legal write to another PG it leads went unanswered", len(c.reps[pr].parked), maxTableWaits, pool.Live())
	}
}

// A legal write tagged with a table the primary gets 12 s late, as across a control-plane failover:
// it is refused naming the primary's older table, so its client backs off and sends it again, and
// the copy sent again is answered OK once the table arrives.
func TestALegalWriteRefusedForALateTableIsServedOnceItArrives(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	f := c.pgFields(pg0)
	next := c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Interval++
	})
	ch := chunkIn(pg0, 4, 1)
	tag := PGFields{Epoch: next.Epoch, PG: pg0, Interval: f.Interval + 1}
	w := c.update(tag, ch, 0, []byte{2}, 0, nil)
	c.runFor(parkFor + 2*RetryAfter)
	rp := c.reply(w)
	if rp.Status != StatusRefused || rp.Epoch >= next.Epoch {
		t.Fatalf("a write parked past parkFor: %+v", rp)
	}
	delete(c.cl.replies, w)
	c.update(tag, ch, 0, []byte{2}, 0, func(u *Update) { u.ID = w })
	c.runFor(2 * RetryAfter)
	if rp, ok := c.cl.replies[w]; ok {
		t.Fatalf("the copy sent again, before the table: %+v", rp)
	}
	c.publish(next, true)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("the copy sent again, once the table arrived: %+v", rp)
	}
}
