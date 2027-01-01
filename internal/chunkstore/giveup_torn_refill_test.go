package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A chunk of 7s is whole on disks 1 and 2, and an interval decided it. Disk 1 misses its overwrite by 8s, returns, and is refilled from
// disk 2. Power fails while disk 1 writes its copy, whose first block writes landed (none of them: -1), and disk 2 never comes back. An operator gives
// the chunk up. Every block must then read as 7, the newest version left whole, whichever disks the PG goes on with.
func TestAGiveUpAfterARefillAPowerCutToreReadsAsOneVersion(t *testing.T) {
	t.Parallel()
	for name, after := range map[string][]Member{
		"alone":               {{Disk: 1}},
		"leads an empty disk": {{Disk: 1}, {Disk: 3}},
		"under an empty disk": {{Disk: 3}, {Disk: 1}},
	} {
		for _, lands := range []int{-1, 0, 5, 12} {
			tbl := rtable(2, 1) // PG 1 has the cluster run disk 3.
			tbl.Pools[0].Replicas = 2
			tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
			c := unfoundRig{rcluster: newRCluster(t, tbl), ch: chunkIn(pg0, 2, 0)}
			whole := func(fill byte) {
				for i := range 4 {
					c.writeWhole(pg0, c.ch, uint16(i)*256, 256, fill)
				}
			}
			whole(7)
			heldReplyInterval(c.rcluster, 2, Member{Disk: 1}, Member{Disk: 2})
			heldReplyInterval(c.rcluster, 3, Member{Disk: 1, Mark: MarkDown}, Member{Disk: 2})
			whole(8)
			mark := len(c.rcluster.passes[0])
			heldReplyTable(c.rcluster, 4, false, Member{Disk: 2}, Member{Disk: 1})
			for i := 0; c.sinceMark(0, mark, func(a *core.Action) bool { return a.Kind == core.ActDiskWrite && a.Len > 16*core.BlockSize }) <= max(lands, 0); i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatalf("disk 1 never writes part %d of its copy", lands)
				}
			}
			c.s.Crash(0, func(_, _ int, _ core.LBA) bool { return lands >= 0 })
			cutOff(c.rcluster, 2)
			c.s.Restart(0)
			heldReplyTable(c.rcluster, 5, false, after...)
			for i := 0; i < 400_000 && !c.active() && c.step(); i++ {
			}
			c.runFor(6 * RetryAfter)
			if st, _ := readBlock(c.rcluster, c.ch); st != StatusUnfound {
				t.Fatalf("%s: before the give-up the chunk reads as status %v; disk 1 holds %+v", name, st, c.listed(0, c.ch))
			}
			c.giveUp(6)
			c.untilActive()
			c.runFor(20 * RetryAfter)
			read := func(to int) (got []byte, st Status) {
				for b := uint32(0); b < core.BlocksPerChunk && st == StatusOK; b += 64 {
					id := c.read(pg0, c.ch, b*core.BlockSize, core.BlockSize, to)
					c.until(id)
					if st = c.reply(id).Status; st == StatusOK {
						got = append(got, c.cl.data[id][0])
					}
				}
				return got, st
			}
			got, st := read(0)
			if bytes.Count(got, []byte{7}) != len(got) {
				t.Errorf("%s, %d parts landed: disk 1 itself serves %v", name, lands, got)
			}
			for k := uint32(7); k < 9; k++ {
				if got, st = read(c.primary(pg0)); st == StatusOK {
					break
				}
				c.giveUp(k)
				c.untilActive()
				c.runFor(20 * RetryAfter)
			}
			if st != StatusOK || bytes.Count(got, []byte{7}) != len(got) {
				t.Errorf("%s, %d parts landed: after three give-ups the chunk reads as status %v, every 64th block %v; disk 1 holds %+v", name, lands, st, got, c.listed(0, c.ch))
			}
		}
	}
}
