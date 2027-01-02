package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// An undecided write of one PG holds the replay point back; a write of another PG after it is in the checkpoint's index. Its header then rots. The disk opens.
func TestADiskOpensPastARottedHeaderItsNewerIndexReads(t *testing.T) {
	t.Parallel()
	for _, slots := range []bool{false, true} {
		for _, n := range []uint16{1, 8, 200, 1023, core.BlocksPerChunk} {
			t.Run(fmt.Sprintf("slots %v, %d blocks", slots, n), func(t *testing.T) {
				var h *harness
				if slots {
					h = newHarnessOn(t, testConfig(), slotGeometry)
				} else {
					h = newHarness(t, testConfig())
				}
				for _, i := range []string{invReads, invReplay, invAcked, invVersions, invMove, invNoSpace} {
					h.inv.Off(i)
				}
				h.oracle, h.bytes = sim.NewOracle[writtenRecord](0, newStoreModel()), nil
				h.s.SetSessions(SessionTable{Next: 1})
				c, other := chunk(1), chunk(2)
				pg := core.PGIndexOf(c.Hash(), 2)
				for ; core.PGIndexOf(other.Hash(), 2) == pg; other.Inode++ {
				}
				h.sync(h.persist(uint32(pg), 2, 5, nil))
				h.sync(h.persist(uint32(1-pg), 2, 1, nil))
				for i := range uint32(6) {
					h.sync(h.memberWrite(chunk(70+i), 0, 1, MakeVersion(1, 1), 7))
				}
				h.s.beginCheckpoint(&h.ctx, true, &h.out)
				h.take()
				h.settle()
				h.gated(other, 0, fill(core.BlockSize, 0xf1), 2)
				h.settle()
				h.sync(h.memberWrite(c, 0, n, MakeVersion(4, 1), 2))
				e, _ := h.s.ix.Lookup(testPool, c, 0)
				for i := range uint32(3) {
					if !h.s.checkpointing {
						h.s.beginCheckpoint(&h.ctx, true, &h.out)
					}
					h.take()
					h.settle()
					h.sync(h.memberWrite(chunk(90+i), 0, 1, MakeVersion(1, 1), 7))
				}
				for i := range uint32(6) {
					h.sync(h.memberWrite(chunk(80+i), 0, 1000, MakeVersion(1, 1), 7))
				}
				loseHeader(h.disk, e.Header, sim.DamageRead)
				restart(h)
			})
		}
	}
}
