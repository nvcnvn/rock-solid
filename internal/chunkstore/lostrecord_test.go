package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A held write whose header rotted is marked unreadable; a restart while it is still undecided
// must keep every acknowledged write logged after it and still hold the gated write, or report
// it in doubt, for its PG's decision.
func TestARestartWithAHeldWritesHeaderRottenKeepsEveryAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		header, fail bool
	}{{"header damaged", true, false}, {"header unreadable", true, true}, {"blocks unreadable", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := newHeldRun(t)
			at := x.dataLBA()
			if c.header {
				at = x.it.lba
			}
			if c.fail {
				x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
					return covers(op, at)
				}})
			} else {
				x.h.disk.FlipBit(at, 100, 1)
			}
			x.writes(t, 3*int(x.cfg.Log.MaxReplayBytes)/(4*core.BlockSize))
			if f := x.h.s.ReplayFloor(); !f.Unreadable {
				t.Fatalf("floor %+v not marked unreadable", f)
			}
			x.h.inv.Off(invReplay)
			x.h.crashIf = nil
			x.h.disk.Crash(func(int, core.LBA) bool { return false })
			if !x.h.reopen(disklog.ModeOpen) {
				t.Fatalf("the store does not serve after the restart: %v", x.h.s.Err())
			}
			x.checkAcked(t)
			g := x.h.s.Gated(testPool, 1)
			doubt := false
			for _, d := range x.h.s.doubt {
				doubt = doubt || d.entry.Chunk == x.z
			}
			if g[0] != 1 && !doubt {
				t.Fatalf("after the restart PG 0 holds %v gated writes and none in doubt", g)
			}
		})
	}
}

// A member's record of an acknowledged write, with acknowledged records after it, has its header
// rot or fail every read that spans it before a restart. The member's store opens, the primary
// keeps the write, every acknowledged write reads back, and the member is refilled with it.
func TestARottenHeaderMidLogLosesNoAcknowledgedWrite(t *testing.T) {
	t.Parallel()
	for _, effect := range []sim.FaultEffect{sim.DamageRead, sim.FailIO} {
		t.Run(fmt.Sprint(effect), func(t *testing.T) {
			t.Parallel()
			geo, err := disklog.GeometryFor(diskBytes)
			if err != nil {
				t.Fatal(err)
			}
			r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
			c := r.c
			a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
			c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
			c.until(c.write(pg0, b, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize)))
			c.settle()
			ms := r.members()
			p, s := c.node(ms[0].Disk), c.node(ms[1].Disk)
			for _, w := range []struct {
				ch core.ChunkID
				v  byte
			}{{a, 0xcc}, {b, 0xdd}} {
				if rp, ok := r.answered(c.write(pg0, w.ch, 0, bytes.Repeat([]byte{w.v}, core.BlockSize)), 10_000_000); !ok || rp.Status != StatusOK {
					t.Fatalf("write %x answered %+v %v", w.v, rp, ok)
				}
			}
			c.settle()
			va := c.newest(p, a)
			e, ok := c.reps[s].Store().Index().Lookup(testPool, a, 0)
			if !ok || e.Header == 0 {
				t.Fatal("the member maps no block 0 of a")
			}
			c.s.Node(uint32(s)).Disk(0).StickyBad(e.Header, e.Header, effect)
			c.s.Crash(uint32(s), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(s))
			r.tick(30_000_000)
			if st := c.reps[s].Store(); st == nil || st.Err() != nil {
				t.Fatalf("the member's store does not serve after the restart: %v", st.Err())
			}
			if got := c.newest(p, a); got < va {
				t.Fatalf("the primary rolled acknowledged %d back to %d", va, got)
			}
			for _, w := range []struct {
				ch core.ChunkID
				v  byte
			}{{a, 0xcc}, {b, 0xdd}} {
				if rp, data := r.read(w.ch); rp.Status != StatusOK || data[0] != w.v {
					t.Fatalf("acknowledged %x reads as % x... (status %d)", w.v, data[:min(4, len(data))], rp.Status)
				}
			}
			c.blockIs(s, a, 0, 0xcc)
		})
	}
}
