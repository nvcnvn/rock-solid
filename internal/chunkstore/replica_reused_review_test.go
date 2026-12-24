package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// W1 waits for disk 3, whose acknowledgments do not come. W2 finds no buffer for its members and is refused, its number given back. The next write
// takes that number, and disks 1 and 2 log it. The primary then holds it whole, as disk 2 does.
func TestAWriteThatTakesARefusedOnesNumberIsWholeAtItsPrimary(t *testing.T) {
	t.Parallel()
	c := newRClusterOn(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()))
	c.settle()
	ch, block := chunkIn(pg0, 1, 0), func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d != 0 || ev.Kind != core.EvNetRecv || ev.Peer != c.loops[2] {
			return false
		}
		frame, _ := Frame(ctx.Pool, &ev.Msg)
		return Kind(frame[1]) == KindAck
	}
	w1 := c.write(pg0, ch, 0, block(1))
	c.runFor(2_000)
	pool := c.s.Node(0).Pool()
	var full []core.IOBuf
	for pool.Available() > core.BlockSize {
		b, err := pool.Alloc(core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		full = append(full, b)
	}
	w2 := c.write(pg0, ch, 0, block(2))
	for n := 0; len(c.reps[0].vers) < 2 && c.cl.replies[w2].Status == 0; n++ {
		if n == 300 || !c.step() {
			t.Fatal("W2 does not come")
		}
	}
	for _, b := range full {
		pool.Free(b)
	}
	c.write(pg0, ch, 0, block(3))
	c.runFor(5_000)
	if _, ok := c.cl.replies[w1]; ok {
		t.Fatal("W1 waits for disk 3 no longer")
	}
	for d := range 2 {
		st := c.reps[d].st
		t.Logf("disk %d: newest %x whole %x", d+1, st.Newest(pg0.Pool, ch), st.Whole(pg0.Pool, ch))
	}
	if a, b := c.reps[0].st.Whole(pg0.Pool, ch), c.reps[1].st.Whole(pg0.Pool, ch); a != b {
		t.Errorf("the primary reports %x whole, disk 2 %x", a, b)
	}
}
