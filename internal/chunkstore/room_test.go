package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// fillAndOverwrite writes new blocks of fresh chunks until the log's live blocks reach live, then
// overwrites single blocks of them at random for four disks' worth of writes, each answered.
func fillAndOverwrite(t *testing.T, geo disklog.Geometry, live uint64) {
	h := newHarnessOn(t, cleanConfig(), geo)
	h.merging = true
	r := core.NewRand(1)
	var chunks []core.ChunkID
	data := make([]byte, core.BlockSize)
	for b := uint64(0); h.s.Log().LiveBlocks() < live; b++ {
		if b%64 == 0 {
			chunks = append(chunks, chunk(uint32(len(chunks)+1)))
		}
		r.Fill(data)
		id := h.write(chunks[len(chunks)-1], uint32(b%64)*core.BlockSize, data, 0)
		h.settle()
		h.ok(id)
	}
	for range 4 * geo.DiskBlocks() {
		overwrite(h, r, chunks, 64)
	}
	h.holds()
}

// A log filled to its room, with nothing but single-block overwrites after, keeps every write
// answered over four disks' worth of them: the cleaner always finds a victim its guard passes.
func TestALogFilledToItsRoomKeepsWriting(t *testing.T) {
	t.Parallel()
	room, ok := disklog.Room(cleanConfig().Log, cleanGeo, movedEntryBytes)
	if !ok || room == 0 {
		t.Fatalf("room %d, %v", room, ok)
	}
	fillAndOverwrite(t, cleanGeo, room)
}
