package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A start answers lost for a decision it found too late. The PG's next decision ends that, and a checkpoint holds it. A rebuild of the index in place, with nothing
// damaged since, answers as a restart does: not lost.
func TestALateDecisionIsLostOnce(t *testing.T) {
	t.Parallel()
	for _, rebuilt := range []bool{false, true} {
		h, _, header := lateMark(t, true, []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 7, Index: 2}, Version: MakeVersion(3, 2)}}, nil)
		h.zero(header)
		restart(h)
		if !h.s.LostPG(testPool, 0, 1) {
			t.Fatal("the late decision is not lost")
		}
		h.sync(h.persist(0, 1, 6, nil))
		past := h.s.Log().DurableLSN()
		for i := uint32(1); h.s.Log().ReplayFloor() < past; i++ {
			if i > 200 {
				t.Fatal("no checkpoint is named")
			}
			h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 9, Index: 1}, 0, 14, MakeVersion(6, i), 9))
			if !h.s.checkpointing {
				h.s.beginCheckpoint(&h.ctx, true, &h.out)
			}
			h.endCheckpoint()
		}
		h.inv.Off(invRebuild)
		if rebuilt {
			if _, err := h.tryRebuild(); err != nil {
				t.Fatal(err)
			}
		} else {
			restart(h)
		}
		if h.s.LostPG(testPool, 0, 1) {
			t.Errorf("rebuilt in place %v: the disk answers lost again", rebuilt)
		}
	}
}
