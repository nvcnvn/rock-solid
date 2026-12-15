package main

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A sparse file's attributes name the chunks of its allocation but its hole, and its purge entry
// those of its range but its hole: a chunk a disk holds in either hole is listed as unnamed.
func TestARestoreNamesNoChunkOfAHole(t *testing.T) {
	f := fileChunks{
		attr:  meta.Attr{Size: 3*core.ChunkSize + 1, AllocEnd: 10, HoleLo: 1, HoleHi: 4},
		purge: meta.Purge{Start: 12 * core.ChunkSize, End: 20, HoleLo: 14, HoleHi: 18},
	}
	named := map[uint64]bool{0: true, 4: true, 5: true, 6: true, 7: true, 8: true, 9: true, 12: true, 13: true, 18: true, 19: true}
	for i := range uint64(22) {
		if got := f.names(i); got != named[i] {
			t.Errorf("chunk %d named %v, want %v", i, got, named[i])
		}
	}
}
