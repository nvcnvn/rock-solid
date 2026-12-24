package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A new voter whose group never gets a leader, its other members away, wrote only its boot rounds, which
// a checkpoint made dead, and holds no blob in the log. Chunk writes go on over one block, a few times the disk
// over, with checkpoints between them. The replica needs no record replayed, so the replay floor follows the
// checkpoints, and the disk takes every write.
func TestAReplicaWithoutBlobsHoldsNoReplayFloor(t *testing.T) {
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 256 << 10
	sh := (&metaShards{t: t, cfg: cfg, on: []int{1}, trio: true}).format()
	sh.r.Settle()
	log := sh.r.S.Log()
	for n := range 100_000 {
		id := sh.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, byte(n)), 0)
		sh.r.Settle()
		if reply, _ := sh.r.Reply(id); reply.Err != nil {
			t.Fatalf("write %d of one block answered %v: floor at %d, the newest manifest at %d, %d segments free; %s has the lowest replay point",
				n, reply.Err, log.ReplayFloor(), log.Manifest().LSN, log.FreeSegments(), sh.r.S.FillView().FloorIndex)
		}
	}
	t.Logf("floor at %d, the newest manifest at %d, %d segments free", log.ReplayFloor(), log.Manifest().LSN, log.FreeSegments())
}
