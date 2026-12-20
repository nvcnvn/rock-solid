package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A store on a stepped loop whose disk hangs under a write, the loop woken by nothing but a message every 300 ms, reports
// its oldest I/O as old as the hang: a message that ends a quiet wait is no end of a stop of the process, which would
// restart that age (#244).
func TestAHungDiskOnAQuietLoopReportsItsIOsWholeAge(t *testing.T) {
	sd := storetest.NewSimDisk(1)
	sl := newStoreLoopOn(t, sd)
	r := storetest.NewRig(t, sl, storetest.Config())
	sd.D.Hang(true)
	r.Write(core.ChunkID{Volume: 1, Inode: 7}, 0, make([]byte, core.BlockSize), 1)
	from := sl.s.Time()
	for range 10 {
		for at := sl.s.Time() + 300_000; ; {
			if next := sl.s.Next(); next == 0 || next > at {
				sl.s.Advance(at)
				break
			}
			sl.s.Step()
		}
		sl.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: 1})
		for sl.s.Next() == sl.s.Time() && sl.s.Step() {
		}
	}
	ctx := sl.l.Context()
	if age, hung := r.S.Oldest(ctx.Now, ctx.Stood), ctx.Now-from; age+core.StopAfter < hung {
		t.Fatalf("hung for %d µs, the disk's oldest I/O is reported %d µs old (Stood %d)", hung, age, ctx.Stood)
	}
}
