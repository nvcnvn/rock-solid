package chunkstore

import "testing"

// A new interval at the same primary sends a write again no sooner than ClientRetryAfter after its last send, as SetTable
// says: tables that come one after the other within it make one resend. Fails with op.at = 0 in SetTable's interval case.
func TestReviewANewIntervalWaitsOutTheRetryAfterTheLastSend(t *testing.T) {
	tbl := rtable(1, 2)
	h := newTClient(t, tbl)
	h.write(1, 0, []byte("a"))
	h.updates()
	from := h.ctx.Now
	for i := range uint32(3) {
		h.ctx.Now += ClientRetryAfter / 10
		next := cloneTable(tbl)
		next.Epoch, next.Pools[0].PGs[0].Interval = uint64(i)+2, i+2
		h.c.SetTable(&h.ctx, next, &h.out)
		h.take()
		if us, _ := h.updates(); len(us) != 0 {
			t.Fatalf("%d µs after its send the write went again, in interval %d", h.ctx.Now-from, i+2)
		}
	}
	h.at(from + ClientRetryAfter)
	if us, _ := h.updates(); len(us) != 1 || us[0].PG.Interval != 4 {
		t.Fatalf("at ClientRetryAfter it sent %+v, want one in interval 4", us)
	}
}
