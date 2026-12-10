package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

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

// heldrot review: a relog read that fails once, as a transient media error does, marks the held
// record unreadable for good; with the PG undecided the floor then never passes it, and other
// chunks' overwrites fill the disk, where before the change the relog was tried again a quarter
// window later and succeeded (TestAnUndecidedGatedWriteDoesNotStallTheCleanerIntoNoSpace's
// workload, with one failed read).
func TestReviewATransientRelogReadErrorDoesNotStallTheCleanerIntoNoSpace(t *testing.T) {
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
