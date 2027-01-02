package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1 is left with the only copy of a chunk, whole by its index, whose blocks went to another chunk, as an older build's torn refill can leave
// it (#706), or are rotten, and the PG gets an empty disk to refill from it. No read gives the other chunk's bytes, and a refill cannot read the
// copy, so the chunk is unfound. The first give-up keeps the copy; once the refill failed on it again the disk knows that no member has the
// blocks, and the next give-up lets the chunk go: it reads as zeros and takes writes (#608).
func TestAGiveUpLetsGoACopyNobodyCanRead(t *testing.T) {
	t.Parallel()
	for name, rot := range map[string]bool{"another chunk's blocks": false, "rotten": true} {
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
		heldReplyTable(c.rcluster, 2, false, Member{Disk: 1}, Member{Disk: 3})
		c.runFor(20 * RetryAfter)
		zeros := false
		for k := uint32(3); k < 5; k++ {
			id := c.read(pg0, c.ch, 0, core.BlockSize, 0)
			c.until(id)
			if st := c.reply(id).Status; st != StatusUnfound {
				t.Errorf("%s: before give-up %d the chunk reads as status %v, want unfound", name, k, st)
			}
			c.giveUp(k)
			c.runFor(20 * RetryAfter)
			id = c.read(pg0, c.ch, 0, core.BlockSize, 0)
			c.until(id)
			if zeros = c.reply(id).Status == StatusOK; zeros && c.cl.data[id][0] != 0 {
				t.Errorf("%s: after give-up %d the chunk reads as % x", name, k, c.cl.data[id][:4])
			}
			if zeros {
				break
			}
		}
		if !zeros {
			t.Errorf("%s: the chunk does not read after two give-ups", name)
		}
		if got := c.readNow(pg0, other, 0, core.BlockSize); got[0] != 9 {
			t.Errorf("%s: the PG's other chunk reads as %d, want 9", name, got[0])
		}
		c.acked(c.ch, 5)
		if got := c.readNow(pg0, c.ch, 0, core.BlockSize); got[0] != 5 {
			t.Errorf("%s: the chunk reads as %d once written again with 5s", name, got[0])
		}
	}
}
