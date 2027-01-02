package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// A disk goes down and its committed age reaches nine minutes, then the leader dies just before
// the next minute's commit and the new leader takes over five seconds later, with a clock that
// reads only five minutes. The disk has been down past refill_after and the new leader has seen
// its record version for the last 65 s, so it must refill its members at once.
func TestAFailoverCountsTheGapBeforeItRefillsADownDisk(t *testing.T) {
	r, in := poolRun(t)
	r.fail(1)
	r.settle(in)
	r.run(9*AgeStep, 0)
	r.settle(in)
	if d := r.disk(1); d.Up || d.Age != 9*AgeStep {
		t.Fatalf("before the failover disk 1 is %+v, want down for %d s", d, 9*AgeStep/sec)
	}
	const seen = 65 * sec
	r.c.cut[r.l] = true
	r.l = r.c.elect()
	r.ctl, r.now = r.load(r.l), 5*60*sec
	r.raw = r.now
	r.ctl.recordAt = r.now - seen
	r.hearAll(0)
	r.run(10*sec, 0)
	r.settle(in)
	age := 9*AgeStep + seen + 10*sec
	if age >= chunkstore.RefillAfter {
		if n := members(r.ctl.Table(), 1); n != 0 {
			t.Fatalf("%d s after the failover, down for %d s and seen %d s before it, disk 1 still has %d PGs on it, want them refilled at once",
				10, age/sec, (seen+10*sec)/sec, n)
		}
	}
}
