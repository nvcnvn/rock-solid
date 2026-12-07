package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A store hosting a shard whose log runs out of room with no write of the shard waiting fails the
// chunk writes that wait, as a store hosting none does, and keeps serving, so its log frees once
// what holds it lets go (#117). A round of the shard failed for room stops it for good: the host
// cannot write a failed round again.
func TestAStallStopsAShardHostOnlyWhenItFailsTheShardsRound(t *testing.T) {
	t.Parallel()
	r := newRaftRig(t, raftConfig(), raftGeometry, 7)
	k := r.shards[0]
	r.write(k, 4, 4000)
	r.settle()
	data := make([]byte, 32<<10)
	limit := 2 * raftGeometry.DiskBlocks() * core.BlockSize / uint64(len(data))
	for i := uint64(0); r.failed == nil; i++ {
		if i == limit {
			t.Fatal("no chunk write failed for room")
		}
		r.chunkWrite(core.ChunkID{Index: uint32(i)}, data)
		for range 4 {
			r.step()
		}
	}
	if !errors.Is(r.failed.Err, disklog.ErrNoSpace) {
		t.Fatalf("a chunk write failed with %v, want no space", r.failed.Err)
	}
	r.settle()
	if !r.s.Serving() {
		t.Fatalf("the store stopped with %v though no round of its shard failed", r.s.Err())
	}
	r.write(k, 1, 4000)
	for r.step() {
	}
	if !errors.Is(r.s.Err(), disklog.ErrNoSpace) {
		t.Fatalf("the store's error is %v once a round of its shard failed for room, want no space", r.s.Err())
	}
}
