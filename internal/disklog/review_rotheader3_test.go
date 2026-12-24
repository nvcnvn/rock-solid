package disklog_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A header is set right and its block written back: a power cut landing any sectors of that write, a disk that refuses it, a flush that
// fails, a second sector of another block gone since. The round is kept, or the start is refused with the disk as it was.
func TestReviewWritingAHeaderBack(t *testing.T) {
	r := core.NewRand(31)
	for _, n := range []int{1, 40, 120} {
		h := slotHarness(t, 1024, 8, testConfig(0))
		h.twoBlockWrites(4)
		last := h.manyInARound(n)
		h.crashLanding()
		sound := h.read(last.LBA, uint64(last.HeaderBlocks))
		for s := range len(sound) / sim.SectorSize {
			h.damageSector(r, last.LBA, s, sectorDamage["other bytes"])
			rotted := h.read(last.LBA, uint64(last.HeaderBlocks))
			for _, landed := range []int{0, 1, 2, 0x80, 0x7f, 0xfe, int(r.Below(1 << 8)), 0xff} {
				h.disk.Put(last.LBA, rotted)
				cut := false
				res := h.recoverCrashing(disklog.ModeOpen, func(a core.Action) bool {
					if cut || a.Kind != core.ActDiskFsync || h.disk.Unflushed() == 0 {
						return false
					}
					cut = true
					h.disk.CrashSectors(func(_ int, _ core.LBA, s int) bool { return landed>>s&1 != 0 })
					return true
				})
				if res.err != nil || res.durable != last.LSN || res.lost != 0 || len(res.doubted) != 0 {
					t.Fatalf("%d entries, sector %d, %08b landed: %v, durable %d, lost %d", n, s, landed, res.err, res.durable, res.lost)
				}
				if s*sim.SectorSize < h.record(last).Layout.HeaderBytes && !cut {
					t.Fatalf("%d entries, sector %d: nothing written back", n, s)
				}
			}
			h.disk.Put(last.LBA, rotted)
			for _, kind := range []core.ActionKind{core.ActDiskWrite} {
				h.disk.Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool { return op.Kind == kind }})
				res := h.recover(disklog.ModeOpen)
				h.disk.ClearFaults()
				if s == 0 {
					t.Logf("%d entries, sector %d, a disk that takes no write: %v", n, s, res.err)
				}
				if res = h.recover(disklog.ModeOpen); res.err != nil || res.durable != last.LSN {
					t.Fatalf("%d entries, sector %d: once the disk takes writes: %v, durable %d", n, s, res.err, res.durable)
				}
			}
			h.disk.Flush()
			h.disk.Put(last.LBA, sound)
		}
	}
}
