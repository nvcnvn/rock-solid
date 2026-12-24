package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A write W1 waits for disk 3, a slow member. The primary's pool has one block left when W2, to the same chunk, comes: it is taken in, and
// there is no buffer to send its members. Then disk 3 fails W1, which ends the interval. The primary asks for the next one, and in it the
// chunk takes writes again: W2, which no member was sent, must not be waited for.
func TestAWriteWithNoBufferForItsMembersDoesNotHoldUpTheNextInterval(t *testing.T) {
	t.Parallel()
	c := newRClusterOn(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()))
	c.settle()
	ch, block := chunkIn(pg0, 1, 0), func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	bad := c.s.Node(2).Disk(0)
	bad.SetSlow(100)
	bad.Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	w1 := c.write(pg0, ch, 0, block(1))
	c.runFor(2_000)
	if _, ok := c.cl.replies[w1]; ok {
		t.Fatal("W1 does not wait for disk 3")
	}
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
		if n == 100 || !c.step() {
			t.Fatal("W2 does not come to the primary")
		}
	}
	for _, b := range full {
		pool.Free(b)
	}
	c.runFor(5 * sec)
	if rp := c.cl.replies[w2]; rp.Status != StatusRefused {
		t.Errorf("W2 is answered %+v, not told to come again", rp)
	}
	if len(c.asks) == 0 {
		t.Fatal("the primary asks for no interval 5 s after disk 3 failed W1")
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	w3 := c.write(pg0, ch, 0, block(3))
	c.runFor(sec)
	if rp, ok := c.cl.replies[w3]; !ok || rp.Status != StatusOK {
		t.Errorf("a write in the next interval is answered %v %+v", ok, rp)
	}
}
