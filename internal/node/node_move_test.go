package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node leaves a silent voter on the faster of its clocks, so a time daemon slowing its boot clock
// cannot hold it past the grace a new leader counts on the slower of its own.
func TestANodeLeavesASilentVoterOnItsFasterClock(t *testing.T) {
	r := three(t)
	r.served(3)
	from, raw := r.ctx.Now, r.ctx.Raw
	r.out.Reset()
	for !r.out.Moved && r.ctx.Now-from <= meta.MoveAfter+Interval {
		r.ctx.Now += Interval
		r.ctx.Raw += Interval * 5 / 4
		r.beat()
	}
	if !r.out.Moved || r.ctx.Raw-raw <= meta.MoveAfter || r.ctx.Now-from > meta.MoveAfter {
		t.Fatalf("moved %v after %d µs on the boot clock, %d on the raw one", r.out.Moved, r.ctx.Now-from, r.ctx.Raw-raw)
	}
}
