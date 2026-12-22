package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Writes stalled behind the read of a held write are answered once that read ends, however it ends and whatever
// happens to the held write, its PG or the store meanwhile; while it does not end the store reports its age.
func TestReview3AStallBehindTheHeldWritesReadEndsWithIt(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ok", "the read fails", "the header fails", "a damaged header", "kept", "dropped", "deleted", "another PG persists",
		"its own PG persists", "more writes come", "a new held write comes", "never", "a crash", "sticky"} {
		t.Run(name, func(t *testing.T) {
			hits, asked := 0, 0
			for phase := range 6 {
				x := newHeldRun(t)
				x.h.merging = true
				x.h.inv.Off(invReplay)
				x.fillTo(17)
				for range phase {
					x.h.sync(x.h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
				}
				var ids []uint64
				send := func(n int) {
					for range n {
						ids = append(ids, x.h.write(chunk(1+uint32(x.r.Below(2))), uint32(x.r.Below(16))*4*core.BlockSize, fill(4*core.BlockSize, 1), 0))
					}
				}
				isRelog := func(a core.Action) bool {
					return a.Kind == core.ActDiskRead && a.IO&cleanIOBit != 0 && a.IO&relogIOBit != 0
				}
				for round := 0; round < 60; round++ {
					send(32)
					var out []core.Action
					n := 0
					for ; n < 20000; n++ {
						if len(out) == 0 && x.h.s.log.Stalled() && slices.ContainsFunc(x.h.queue, isRelog) {
							for _, a := range x.h.queue {
								if isRelog(a) {
									out = append(out, a)
								}
							}
							x.h.queue = slices.DeleteFunc(x.h.queue, isRelog)
						}
						if !x.h.step() {
							break
						}
					}
					if n == 20000 {
						t.Fatal("does not settle")
					}
					if len(out) > 0 && x.h.s.log.Stalled() {
						hits++
						waiting := 0
						for _, id := range ids {
							if _, ok := x.h.replies[id]; !ok {
								waiting++
							}
						}
						asked += waiting
						hdr, data := core.LBA(0), core.LBA(0)
						for _, a := range out {
							if a.IO&1 != 0 {
								hdr = a.LBA
							} else {
								data = a.LBA
							}
						}
						it := *oldestHeld(x.h.s)
						failAt := func(lba core.LBA) {
							done := false
							x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
								hit := (!done || name == "sticky") && op.Kind == core.ActDiskRead && op.LBA == lba
								done = done || hit
								return hit
							}})
						}
						switch name {
						case "the read fails", "sticky":
							failAt(data)
						case "the header fails":
							failAt(hdr)
						case "a damaged header":
							x.h.disk.FlipBit(hdr, 100, 1)
						case "kept", "dropped":
							keep := uint64(0)
							if name == "kept" {
								keep = it.entry.Version
							}
							if _, err := x.h.s.Settle(&x.h.ctx, testPool, it.entry.Chunk, keep, &x.h.out); err != nil {
								t.Fatal(err)
							}
							x.h.changed = true
							x.h.bytes.settle(it.entry.Chunk, keep)
							x.h.take()
						case "deleted":
							x.h.drop(it.entry.Chunk, 3)
						case "another PG persists":
							x.h.persist(1, 2, 3, nil)
						case "its own PG persists":
							x.h.persist(0, 1, 3, []ChunkVersion{{Chunk: it.entry.Chunk, Version: it.entry.Version}})
						case "more writes come":
							send(100)
						case "a new held write comes":
							for i := range uint32(8) {
								x.h.gated(chunk(500+i), 0, fill(2*core.BlockSize, 9), 2)
							}
						case "never":
							x.h.ctx.Now += 30 * second
							x.h.ctx.Raw += 30 * second
							for x.h.step() {
							}
							if age := x.h.s.Oldest(x.h.ctx.Now, 0); age < 30*second {
								t.Fatalf("the store reports %d as the age of its oldest IO", age)
							}
						case "a crash":
							x.h.disk.Crash(func(int, core.LBA) bool { return false })
							if !x.h.reopen(disklog.ModeOpen) {
								t.Fatalf("not serving: %v", x.h.s.Err())
							}
							x.h.sync(x.h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
							x.h.sync(x.h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
							if rl := &x.h.s.cl.relog; rl.lsn != 0 || rl.reads != 0 {
								t.Fatalf("relog after the restart: %+v", rl)
							}
							ids = nil
							out = nil
						}
						x.h.queue = append(x.h.queue, out...)
						for n = 0; n < 20000 && x.h.step(); n++ {
						}
						if n == 20000 {
							t.Fatal("does not settle")
						}
					} else if len(out) > 0 {
						x.h.queue = append(x.h.queue, out...)
						for x.h.step() {
						}
					}
					failed := 0
					for _, id := range ids {
						r, ok := x.h.replies[id]
						if !ok {
							t.Fatalf("phase %d round %d: write %d unanswered; relog %+v stalled %v", phase, round, id, x.h.s.cl.relog, x.h.s.log.Stalled())
						}
						if r.Err != nil {
							failed++
						}
					}
					if rl := &x.h.s.cl.relog; rl.lsn != 0 || rl.reads != 0 || rl.hdr != core.NoBuf || rl.data != core.NoBuf || rl.sent {
						t.Fatalf("relog at rest: %+v", rl)
					}
					ids = ids[:0]
					if name == "a crash" && hits > 0 {
						break
					}
				}
			}
			t.Log(fmt.Sprintf("%d stalls behind a read, %d writes waiting in them", hits, asked))
			if hits == 0 {
				t.Fatal("no stall met the read")
			}
		})
	}
}
