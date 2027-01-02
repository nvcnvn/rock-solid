package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1 is left with the only copy of a chunk, whole by its index, whose blocks went to another chunk, as an older build's torn refill can leave
// it (#706), or are rotten. An operator gives the chunk up. No read then gives the other chunk's bytes. The give-up keeps the copy, as it
// reads no block of it, so the chunk stays unreadable (#608), until the disk that holds it is declared lost.
func TestAGiveUpOfAChunkWhoseOnlyCopyHoldsAnothersBlocksNeverReadsThem(t *testing.T) {
	t.Parallel()
	for name, after := range map[string][]Member{"alone": {{Disk: 1}}, "leads an empty disk": {{Disk: 1}, {Disk: 3}}} {
		for _, rot := range []bool{false, true} {
			tbl := rtable(2, 1) // PG 1 has the cluster run disk 3.
			tbl.Pools[0].Replicas = 2
			tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
			c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 2, 0)}
			other := chunkIn(pg0, 2, 1)
			c.acked(c.ch, 7)
			c.acked(other, 9)
			if rot {
				c.rotAt(0, c.ch, 0, 0)
			} else {
				misplace(t, c.reps[0].Store(), c.ch, other, 0)
			}
			cutOff(c.rcluster, 2)
			heldReplyTable(c.rcluster, 2, false, after...)
			c.runFor(6 * RetryAfter)
			for k := uint32(3); k < 6; k++ {
				c.giveUp(k)
				c.runFor(20 * RetryAfter)
				id := c.read(pg0, c.ch, 0, core.BlockSize, 0)
				c.until(id)
				if rp := c.reply(id); rp.Status == StatusOK {
					t.Errorf("%s, rot %v, after give-up %d: the chunk reads as % x...", name, rot, k, c.cl.data[id][:4])
				}
			}
			if len(after) > 1 {
				// The chunk is unfound again after each give-up, and takes no write. The operator's way out: the disk with the bad copy is
				// declared lost once the other disk holds the PG's other chunks, and the chunk given up, which no disk then holds.
				cutOff(c.rcluster, 1)
				heldReplyTable(c.rcluster, 6, true, Member{Disk: 3})
				c.giveUp(7)
				c.runFor(20 * RetryAfter)
				for ch, want := range map[core.ChunkID]byte{c.ch: 0, other: 9} {
					if got := c.readNow(pg0, ch, 0, core.BlockSize); got[0] != want {
						t.Errorf("%s, rot %v: with disk 1 lost chunk %v reads as %d, want %d", name, rot, ch, got[0], want)
					}
				}
			}
			c.acked(c.ch, 5)
			if got := c.readNow(pg0, c.ch, 0, core.BlockSize); got[0] != 5 {
				t.Errorf("%s, rot %v: the chunk reads as %d once written again with 5s", name, rot, got[0])
			}
		}
	}
}
