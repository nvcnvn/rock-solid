package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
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

// Review of #362: 64 writers of a block and 6 of 1 MiB to each of two PGs of disk 1, whose member disk 4 is well or 20 times slower: the
// slowest answer of each kind, without and with the share and the line. It reports, and fails for nothing.
func TestReviewSmallWritersBesideLargeOnes(t *testing.T) {
	for _, slow := range []uint64{1, 20} {
		for _, share := range []bool{false, true} {
			t.Run(fmt.Sprintf("disk 4 %d times slower, share %v", slow, share), func(t *testing.T) {
				tbl := rtable(2, 2)
				tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 4}}
				tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
				s := reviewLoad(t, tbl, share, 32<<20)
				s.s.Node(3).Disk(0).SetSlow(slow)
				for pg := range uint32(2) {
					s.add(pg, 1, 64)
					s.add(pg, 256, 6)
				}
				s.run(10 * sec)
				for pg := range uint32(2) {
					for _, blocks := range []int{1, 256} {
						var done, none int
						var worst core.Tick
						for _, q := range s.reqs {
							if q.pg.Index == pg && q.blocks == blocks {
								if done, worst = done+q.done, max(worst, q.worst); q.done == 0 {
									none++
								}
							}
						}
						t.Logf("PG %d, %d blocks: %d writes, the slowest %d ms, %d writers with no answer", pg, blocks, done, worst/1000, none)
					}
				}
				t.Logf("%d refused", s.refused)
			})
		}
	}
}

// Review of #362: every disk leads and is a member, and clients have far more whole-chunk writes to send than the shares take: a client's
// write past the share, with the copies made of it for the log, must leave room for another loop's copy, or every loop waits for the others for good.
func TestReviewLoopsFullOfWholeChunkWritesGoOn(t *testing.T) {
	for _, pool := range []int{64, 32, 24, 16} {
		t.Run(fmt.Sprintf("a pool of %d MiB", pool), func(t *testing.T) {
			tbl := rtable(4, 2)
			for i := range uint32(4) {
				tbl.Pools[0].PGs[i].Members = []Member{{Disk: i + 1}, {Disk: (i+1)%4 + 1}, {Disk: (i+2)%4 + 1}}
			}
			s := reviewLoadOn(t, tbl, pool<<20)
			for pg := range uint32(4) {
				s.add(pg, 512, 1)
				s.add(pg, 1024, 5)
			}
			s.run(3 * sec)
			was, _ := s.total(0, 4)
			s.run(3 * sec)
			done, worst := s.total(0, 4)
			var held []int
			for n := range 4 {
				held = append(held, s.s.Node(uint32(n)).Pool().Shared()>>20)
			}
			t.Logf("%d writes in 3 s, then %d, the slowest %d ms; the shares hold %v MiB, %d refused", was, done-was, worst/1000, held, s.refused)
			if done == was {
				t.Errorf("no write is answered any more")
			}
		})
	}
}
