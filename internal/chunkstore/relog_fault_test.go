package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// heldRun is a store on a small disk holding one undecided gated write, item it of chunk z at
// version v, and the last data of each other write it acknowledged since.
type heldRun struct {
	h    *harness
	z    core.ChunkID
	v    uint64
	it   item
	cfg  Config
	geo  disklog.Geometry
	last map[[2]uint32][]byte
	r    *core.Rand
}

func newHeldRun(t *testing.T) *heldRun {
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 96}
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = 8 * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	h := newHarnessOn(t, cfg, geo)
	h.inv.Off(invReads)
	z := chunk(3)
	h.sync(h.persist(0, 1, 2, nil))
	h.gated(z, 0, fill(2*core.BlockSize, 0x5a), 2)
	h.settle()
	return &heldRun{h: h, z: z, v: uint64(h.s.Newest(testPool, z)), it: *oldestHeld(h.s), cfg: cfg, geo: geo,
		last: map[[2]uint32][]byte{}, r: core.NewRand(7)}
}

func (x *heldRun) dataLBA() core.LBA {
	return x.it.lba + core.LBA(x.it.headerBlocks) + core.LBA(x.it.payload/core.BlockSize)
}

func (x *heldRun) writes(t *testing.T, n int) {
	for i := range n {
		data := make([]byte, 4*core.BlockSize)
		x.r.Fill(data)
		c, off := 1+uint32(x.r.Below(2)), uint32(x.r.Below(16))*4*core.BlockSize
		id := x.h.write(chunk(c), off, data, 0)
		x.h.settle()
		if err := x.h.reply(id).Err; err != nil {
			t.Fatalf("write %d with the gated write undecided: %v (floor %+v)", i, err, x.h.s.ReplayFloor())
		}
		x.last[[2]uint32{c, off}] = data
	}
}

// A relog read that fails once, as a transient media error does, is tried again: with the PG
// undecided, other chunks' overwrites must not fill the disk behind the held floor
// (TestAnUndecidedGatedWriteDoesNotStallTheCleanerIntoNoSpace's workload, with one failed read).
func TestATransientRelogReadErrorDoesNotStallTheCleanerIntoNoSpace(t *testing.T) {
	t.Parallel()
	x := newHeldRun(t)
	at, failed := x.dataLBA(), false
	x.h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
		hit := !failed && op.Kind == core.ActDiskRead && op.LBA == at
		failed = failed || hit
		return hit
	}})
	x.writes(t, int(x.geo.SegmentCount*x.geo.SegmentBlocks)/5*4)
	if !failed {
		t.Fatal("the relog never read the held write's blocks")
	}
	if f := x.h.s.ReplayFloor(); !f.Held || f.LagBytes >= 2*f.WindowBytes {
		t.Fatalf("replay floor %+v: the gated write lags past two windows after one failed read", f)
	}
}

// Whichever way the PG decides a held write whose record fails to read, the floor is released,
// the live counts balance, the disk takes a disk's worth of overwrites, and a restart serves
// every acknowledged write.
func TestAnUnreadableHeldWriteDecidedReleasesTheFloor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		header, fail bool
		keep         bool
	}{
		{"blocks unreadable, kept", false, true, true}, {"blocks unreadable, dropped", false, true, false},
		{"header unreadable, kept", true, true, true}, {"header unreadable, dropped", true, true, false},
		{"header damaged, kept", true, false, true}, {"header damaged, dropped", true, false, false},
	} {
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
				disklogtest.RotHeader(x.h.disk, at, 100, 1)
			}
			x.writes(t, 3*int(x.cfg.Log.MaxReplayBytes)/(4*core.BlockSize))
			if f := x.h.s.ReplayFloor(); !f.Unreadable {
				t.Fatalf("floor %+v not marked unreadable", f)
			}
			keep := uint64(0)
			if c.keep {
				keep = x.v
			}
			x.h.sync(x.h.persist(0, 1, 3, []ChunkVersion{{Chunk: x.z, Version: keep}}))
			x.h.settleChunk(x.z, keep)
			x.h.settle()
			if f := x.h.s.ReplayFloor(); f.Held {
				t.Fatalf("the decided write still holds the floor: %+v", f)
			}
			if err := x.h.s.CheckUsage(); err != nil {
				t.Fatalf("usage after the decision: %v", err)
			}
			x.writes(t, int(x.geo.SegmentCount*x.geo.SegmentBlocks)/5*2)
			x.h.disk.ClearFaults()
			x.h.inv.Off(invReplay)
			x.h.crashIf = nil
			x.h.disk.Crash(func(int, core.LBA) bool { return false })
			if !x.h.reopen(disklog.ModeOpen) {
				t.Fatalf("the store does not serve after the restart: %v", x.h.s.Err())
			}
			x.checkAcked(t)
			if err := x.h.s.CheckUsage(); err != nil {
				t.Fatalf("usage after the restart: %v", err)
			}
		})
	}
}

// covers reports whether op reads block at, as a bad sector fails every read that spans it.
func covers(op sim.DiskOp, at core.LBA) bool {
	return op.Kind == core.ActDiskRead && op.LBA <= at && at < op.LBA+core.LBA(op.Blocks)
}

func (x *heldRun) checkAcked(t *testing.T) {
	for k, want := range x.last {
		if got := x.h.readNow(chunk(k[0]), k[1], uint32(len(want))); !bytes.Equal(got, want) {
			t.Fatalf("acknowledged write to chunk %d at %d reads %x, want %x", k[0], k[1], got[:8], want[:8])
		}
	}
}

// A relog that starts while a burst of writes waits in the log goes ahead of them: behind them it
// would land only after they filled the disk with the floor still held, and with no segment
// older than the floor left to clean, the disk would stay full (#345).
func TestARelogGoesAheadOfWritesQueuedBeforeIt(t *testing.T) {
	t.Parallel()
	x := newHeldRun(t)
	x.h.s.plant.noAdmission = true
	for f := x.h.s.ReplayFloor(); f.LagBytes+8*5*core.BlockSize < f.WindowBytes; f = x.h.s.ReplayFloor() {
		x.writes(t, 1)
	}
	var ids []uint64
	for range int(x.geo.SegmentCount*x.geo.SegmentBlocks) / 5 {
		data := make([]byte, 4*core.BlockSize)
		x.r.Fill(data)
		c, off := 1+uint32(x.r.Below(2)), uint32(x.r.Below(16))*4*core.BlockSize
		ids = append(ids, x.h.write(chunk(c), off, data, 0))
		x.last[[2]uint32{c, off}] = data
	}
	x.h.settle()
	for i, id := range ids {
		if err := x.h.reply(id).Err; err != nil {
			t.Fatalf("write %d of the burst: %v (floor %+v)", i, err, x.h.s.ReplayFloor())
		}
	}
	if f := x.h.s.ReplayFloor(); !f.Held || f.LagBytes >= 2*f.WindowBytes {
		t.Fatalf("replay floor %+v: the burst ran past the relog", f)
	}
	x.checkAcked(t)
}
