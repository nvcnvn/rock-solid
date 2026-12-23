package chunkstore

import (
	"fmt"
	"testing"
)

// Review of #362: one client keeps 32 MiB in flight to four disks, 16 PGs, three copies of each write: how long its slowest write takes,
// with and without the share. It reports, and fails for nothing.
func TestReviewOneClientsSlowestWrite(t *testing.T) {
	for _, slow := range []uint64{1, 10} {
		for _, blocks := range []int{256, 1024} {
			for _, share := range []bool{false, true} {
				t.Run(fmt.Sprintf("disks %d times slower, %d blocks, share %v", slow, blocks, share), func(t *testing.T) {
					tbl := rtable(16, 2)
					for i := range uint32(16) {
						tbl.Pools[0].PGs[i].Members = []Member{{Disk: i%4 + 1}, {Disk: (i+1+i/4%2)%4 + 1}, {Disk: (i+3)%4 + 1}}
					}
					s := reviewLoad(t, tbl, share, 64<<20)
					for d := range 4 {
						s.s.Node(uint32(d)).Disk(0).SetSlow(slow)
					}
					n := 8192 / blocks
					for i := range n {
						s.add(uint32(i*7%16), blocks, 1)
					}
					s.run(3 * sec)
					done, worst := s.total(0, 16)
					t.Logf("%d writes, %d MiB/s, the slowest %d ms, %d refused", done, done*blocks/256/3, worst/1000, s.refused)
				})
			}
		}
	}
}
