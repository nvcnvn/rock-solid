package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A node missed a give-up of PG 0's interval 1 and then the split of the pool, whose table copies
// that give-up, with its chunks, into both halves. It adopts the split table as its first table.
// Both halves must block peering until each chunk their give-up records is reverted.
func TestASplitGiveUpBlocksPeeringOfBothHalves(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	ms := upMembers(1, 2, 3)
	x, y := chunkIn(pg0, 2, 0), chunkIn(pg1, 2, 0)
	g := []GiveUp{{Interval: 1, Drop: true, Chunks: []core.ChunkID{x, y}}}
	tbl := Table{Epoch: 3, Pools: []PoolTable{{ID: testPool, Replicas: 3, MinLive: 2, Split: 3, PGs: []PGEntry{
		{Interval: 3, Activated: 2, Members: ms, Past: []PastInterval{{Interval: 2, MinLive: 2, Members: ms}}, GiveUps: g},
		{Interval: 3, Activated: 2, Members: ms, Past: []PastInterval{{Interval: 2, MinLive: 2, Members: ms}}, GiveUps: g},
	}}}}
	r := &Replica{st: h.s}
	r.noteDrops(&Table{}, &tbl)
	if !r.dropping(pg0) || !r.dropping(pg1) {
		t.Fatalf("after adopting the split table, peering is blocked for PG 0: %v, PG 1: %v; drops %+v", r.dropping(pg0), r.dropping(pg1), r.drops)
	}
}
