package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Question 4: a disk with no room missed a delete made in that many pieces, each a power of two of blocks.
func TestReview3ADeleteInPiecesOnADiskWithNoRoom(t *testing.T) {
	defer func() { rv3Pieces = 1 }()
	defer func() { rv3Walk = 16 }()
	for _, own := range []bool{false, true} {
		for _, known := range []bool{false, true} {
			for _, rv3Walk = range []int{16, 1 << 20} {
				for _, pieces := range []int{16, 32} {
					rv3Pieces = pieces
					d := newShortRun(t, returnSegments, 16, known, own, true)
					marks, from, whole := d.marks(), d.s.Time(), false
					st := d.reps[d.small].Store
					for d.s.Time() < from+3*60*60*sec {
						d.run(sec)
						_, down := d.det.Down(d.id)
						if whole = !down && d.listed(d.small, d.missed).ListedIn == 0 && d.listed(d.small, d.old).ListedIn == 0; whole {
							break
						}
					}
					t.Logf("primary %v, %d pieces: whole %v after %d s, marks changed %d times, %d blocks held, limit %d, room known %v", own, pieces, whole, (d.s.Time()-from)/sec, d.marks()-marks, st().Fill(), rv3Walk, known)
				}
			}
		}
	}
}

// The chunk's flag at 15 to 18 and 1,024 punched runs, after a restart too, and with one block past them.
func TestReview3TheEmptyFlagAroundItsLimit(t *testing.T) {
	h := newHarness(t, testConfig())
	h.merging = true
	h.sync(h.persist(0, 1, 2, nil))
	runs := []uint32{1, 15, 16, 17, 18, core.BlocksPerChunk}
	want := map[core.ChunkID]bool{}
	for i, n := range runs {
		for k, extra := range []bool{false, true} {
			c := chunk(uint32(10*i + k + 1))
			for b := range n {
				h.sync(h.write(c, b*core.BlockSize, fill(core.BlockSize, 1), 0))
			}
			for b := range n {
				h.sync(h.punch(c, b*core.BlockSize, core.BlockSize, 0))
			}
			if extra && n < core.BlocksPerChunk {
				h.sync(h.write(c, n*core.BlockSize, fill(core.BlockSize, 1), 0))
			}
			want[c] = n <= 16 && !extra
		}
	}
	look := func(when string) {
		got, _ := h.peerState(0, 1)
		for _, p := range got {
			if w, ok := want[p.Chunk]; ok && p.Empty != w {
				t.Errorf("%s: chunk %v empty %v, want %v", when, p.Chunk, p.Empty, w)
			}
		}
	}
	look("live")
	restart(h)
	look("after a restart")
}
