package tcp

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A frame of a write cut off in the middle by its connection's end gives its room back: the pool then takes as many writes as before.
func TestAWriteCutOffInTheMiddleGivesItsRoomBack(t *testing.T) {
	const size = 1 << 20
	pool := testPool(size)
	pool.KeepFree(size/4, size/8)
	use := func([]byte) core.BufUse { return core.UseCopy }
	stream := encode(kindMsg, []byte("R"), make([]byte, 64<<10))
	for range 100 {
		d := decoder{use: use}
		var f frame
		in := append([]byte(nil), stream[:len(stream)/2]...)
		if ok, err := d.take(pool, &in, &f); ok || err != nil || d.data == core.NoBuf {
			t.Fatalf("half a frame: %v %v", ok, err)
		}
		d.reset(pool)
		if d.use == nil {
			t.Fatal("the decoder forgets what its frames are for")
		}
	}
	n := 0
	for {
		if _, err := pool.AllocFor(64<<10, core.UseCopy); err != nil {
			break
		}
		n++
	}
	if n != 14 {
		t.Fatalf("%d copies fit after 100 cut off, want 14", n)
	}
}
