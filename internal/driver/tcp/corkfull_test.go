package tcp

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A dial whose peer answers at once, but whose sender queued more frames meanwhile than a connection
// holds (the loop's maxIOV): the rest wait in the driver, and the messages go out in order once the
// peer's hello is read. With sendUnheard, as before the wait, they do.
func TestADialWithAFullQueueStillHearsItsPeersHello(t *testing.T) {
	for _, unheard := range []bool{true, false} {
		t.Run(fmt.Sprintf("sendUnheard=%v", unheard), func(t *testing.T) {
			const reserve = 1 << 20
			r := newRig(t, 2, 2<<20+reserve)
			a, b := r.nodes[0], r.nodes[1]
			a.d.sendUnheard = unheard
			a.pool.Reserve(reserve)
			block := bytes.Repeat([]byte{7}, core.BlockSize)
			var want []string
			for i := range 40 {
				name := fmt.Sprint("image", i)
				a.sendReserved(b.id, name, block)
				a.m.sends[len(a.m.sends)-1].Reply = true
				want = append(want, name)
			}
			a.fire()
			r.step(20)
			start := r.s.Time()
			for len(b.m.recvs) < len(want) && len(a.m.lost)+len(b.m.lost) == 0 && r.s.Time()-start <= 2*holdLimit {
				r.retry()
			}
			if !slices.Equal(b.names(), want) || len(a.m.lost)+len(b.m.lost) != 0 {
				t.Fatalf("after %d ms b got %d of %d messages; a lost %v, b lost %v; a's link: %+v", (r.s.Time()-start)/1000, len(b.m.recvs), len(want), a.m.lost, b.m.lost, link(a.d, b.id.Node))
			}
		})
	}
}

// A sender whose pool is full but for three blocks dials: one goes to the hello, two to the first message,
// and the second message waits for room. Another user of the pool takes the block the hello leaves. The
// first message's buffer would carry the second, once the peer's hello is read: nothing else in the pool
// is freed, as when all of it is writes that wait for this peer's answers.
func TestADialFromAFullPoolStillHearsItsPeersHello(t *testing.T) {
	for _, unheard := range []bool{true, false} {
		t.Run(fmt.Sprintf("sendUnheard=%v", unheard), func(t *testing.T) {
			r := newRig(t, 2, 1<<20)
			a, b := r.nodes[0], r.nodes[1]
			a.d.sendUnheard = unheard
			data := bytes.Repeat([]byte{1}, core.BlockSize)
			a.send(b.id, "one", data, false)
			a.send(b.id, "two", data, false)
			held := fill(a.pool)
			defer func() { release(a.pool, held) }()
			for range 3 {
				a.pool.Free(held[len(held)-1])
				held = held[:len(held)-1]
			}
			a.fire()
			a.l.Pass()
			if x, err := a.pool.Alloc(core.BlockSize); err == nil {
				held = append(held, x)
			}
			r.step(20)
			start := r.s.Time()
			for len(b.m.recvs) < 2 && len(a.m.lost)+len(b.m.lost) == 0 && r.s.Time()-start <= 2*holdLimit {
				r.retry()
			}
			if !slices.Equal(b.names(), []string{"one", "two"}) || len(a.m.lost)+len(b.m.lost) != 0 {
				t.Fatalf("after %d ms b got %q; a lost %v, b lost %v; a's link: %+v", (r.s.Time()-start)/1000, b.names(), a.m.lost, b.m.lost, link(a.d, b.id.Node))
			}
		})
	}
}
