package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// A disk holds an older whole version of a chunk, then logs a newer write whose
// entry naming its writer closes one record and whose blocks all lie in the next
// record, and that record's header is lost. The lost record may have held the
// write's blocks, so the disk must not report the older version whole without
// doubt.
func TestADiskThatLostAllBlocksOfAWriteDoubtsIt(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.numbered(b, 0, 4, MakeVersion(2, 1), 5))
	h.sync(h.persist(0, 1, 3, nil))
	x := h.numbered(a, 0, 25, MakeVersion(3, 1), 1)
	h.sync(h.numbered(b, 0, 8, MakeVersion(3, 1), 2))
	h.ok(x)
	writer := false
	for _, r := range h.records {
		if n := len(r.entries); r.entries[n-1].Kind == disklog.EntryWriter && r.entries[n-1].Chunk == b {
			writer = true
		}
	}
	if !writer {
		t.Fatal("no record ends with the newer write's writer entry")
	}
	var heads []core.LBA
	for blk := range uint16(8) {
		e, ok := h.s.Index().Lookup(testPool, b, blk)
		if !ok || e.Header == 0 {
			t.Fatalf("no record of block %d", blk)
		}
		if !slices.Contains(heads, e.Header) {
			heads = append(heads, e.Header)
		}
	}
	if len(heads) != 1 {
		t.Fatalf("the newer write's blocks lie in %d records, want one", len(heads))
	}
	disklogtest.RotHeader(h.disk, heads[0], 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		t.Fatalf("the store opens with %v, lost LSN %d", h.s.Err(), h.s.LostLSN())
	}
	got, _ := h.peerState(0, 1)
	seen := false
	for _, p := range got {
		if p.Chunk != b {
			continue
		}
		seen = true
		if p.Whole == MakeVersion(2, 1) && p.Doubt == 0 {
			t.Errorf("the disk lost every block record of the newer write and reports the older version clean: %+v", p)
		}
	}
	if !seen {
		t.Fatalf("the disk reports nothing of the chunk it still maps at %#x", MakeVersion(2, 1))
	}
}
