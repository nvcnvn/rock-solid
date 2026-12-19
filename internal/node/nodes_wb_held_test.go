package node

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// unheld checks invWbHeld: the first chunk, by inode and index, whose newest version in acked, those writes were
// answered OK with, no disk holds whole, nor a later version, as whole gives each disk's newest whole version. The
// quiet time's reads sample the files through the kernel's page cache, which most of them never leave, so a give-up
// that dropped a version found whole would go unseen by them.
func unheld(acked map[chunkstore.ChunkVersion]bool, whole func(core.ChunkID) []uint64) error {
	newest := map[core.ChunkID]uint64{}
	for k := range acked {
		newest[k.Chunk] = max(newest[k.Chunk], k.Version)
	}
	var lost []chunkstore.ChunkVersion
	for c, v := range newest {
		if !slices.ContainsFunc(whole(c), func(h uint64) bool { return h >= v }) {
			lost = append(lost, chunkstore.ChunkVersion{Chunk: c, Version: v})
		}
	}
	if len(lost) == 0 {
		return nil
	}
	slices.SortFunc(lost, func(a, b chunkstore.ChunkVersion) int {
		return cmp.Or(cmp.Compare(a.Chunk.Inode, b.Chunk.Inode), cmp.Compare(a.Chunk.Index, b.Chunk.Index))
	})
	return fmt.Errorf("%d chunks, first %v at %d.%d, whole at %v", len(lost), lost[0].Chunk, lost[0].Version>>32, uint32(lost[0].Version), whole(lost[0].Chunk))
}

// TestUnheldNamesAChunkWhoseNewestAcknowledgedVersionNoDiskHolds: chunk 3 was acknowledged at 1.126 and 1.127 and
// disks hold only 1.126 whole, so its newest acknowledged write is lost; chunk 2, acknowledged at 1.40 and held whole at
// the later 1.41, is not.
func TestUnheldNamesAChunkWhoseNewestAcknowledgedVersionNoDiskHolds(t *testing.T) {
	c2, c3 := core.ChunkID{Volume: 1, Inode: 2, Index: 2}, core.ChunkID{Volume: 1, Inode: 2, Index: 3}
	acked := map[chunkstore.ChunkVersion]bool{{Chunk: c2, Version: 1<<32 | 40}: true, {Chunk: c3, Version: 1<<32 | 126}: true, {Chunk: c3, Version: 1<<32 | 127}: true}
	whole := map[core.ChunkID][]uint64{c2: {0, 1<<32 | 41}, c3: {1<<32 | 126, 0}}
	err := unheld(acked, func(c core.ChunkID) []uint64 { return whole[c] })
	if err == nil {
		t.Fatal("no chunk named while chunk 3's acknowledged 1.127 is whole on no disk")
	}
	if want := fmt.Sprintf("1 chunks, first %v at 1.127", c3); !strings.HasPrefix(err.Error(), want) {
		t.Errorf("named %v, want %s", err, want)
	}
	whole[c3][1] = 1<<32 | 127
	if err := unheld(acked, func(c core.ChunkID) []uint64 { return whole[c] }); err != nil {
		t.Errorf("named %v with every newest acknowledged version whole", err)
	}
}
