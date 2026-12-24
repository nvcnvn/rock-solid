package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// A disk lost the record of an acknowledged write under a newer one of chunk b, and a checkpoint has passed the record since. The
// PG's next decision lists b on it for the version it maps, and the record of that list alone is lost before the refill, the
// decision's marker sound. The disk still names b in doubt, at each later start, and the next peering lists it, though another
// disk answers for the PG. With markerEndsDoubt, and the gap in what replay still holds of b unseen (gapsUnseen), it claims b whole and serves the block as it was before the lost write.
func TestAChunkStaysInDoubtPastADecisionWhoseListIsLost(t *testing.T) {
	for _, ends := range []bool{false, true} {
		h := newRecoveryHarness(t)
		h.plant.markerEndsDoubt, h.plant.gapsUnseen = ends, ends
		b, other, last := core.ChunkID{Volume: 1, Inode: 7, Index: 2}, core.ChunkID{Volume: 1, Inode: 7, Index: 5}, core.ChunkID{Volume: 1, Inode: 7, Index: 3}
		v := MakeVersion(3, 3)
		h.sync(h.persist(0, 1, 3, nil))
		h.sync(h.numbered(b, 0, 1, MakeVersion(3, 1), 1))
		h.sync(h.numbered(b, 0, 1, MakeVersion(3, 2), 2))
		x, _ := h.s.Index().Lookup(testPool, b, 0)
		h.sync(h.numbered(b, 1, 1, v, 3))
		disklogtest.RotHeader(h.disk, x.Header, 60, 1)
		h.inv.Off(invReplay)
		h.inv.Off(invReads)
		h.inv.Off(invAcked)
		restart(h)
		first := h.s.LostLSN()
		for i := uint32(1); h.s.Log().ReplayFloor() <= first; i++ {
			if i == 500 {
				t.Fatalf("replay floor %d, not past the lost record %d after %d writes", h.s.Log().ReplayFloor(), first, i)
			}
			h.sync(h.numbered(other, uint16(i%8), 1, MakeVersion(3, i), byte(i)))
		}
		h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: v}}))
		h.sync(h.numbered(last, 0, 1, MakeVersion(4, 1), 9))
		y, _ := h.s.Index().Lookup(testPool, last, 0)
		magic := string(h.disk.Read(y.Header, 1)[:4])
		var heads []core.LBA
		for l := y.Header; len(heads) < 3; l-- {
			if string(h.disk.Read(l, 1)[:4]) == magic {
				heads = append(heads, l)
			}
		}
		i := slices.IndexFunc(h.records, func(r writtenRecord) bool { return len(r.entries) == 1 && r.entries[0].Kind == disklog.EntryMissing })
		if i < 0 {
			t.Fatal("the list shares its record")
		}
		disklogtest.RotHeader(h.disk, heads[2], 60, 1)
		for start := range 2 {
			restart(h)
			if h.s.Err() != nil || h.s.LostLSN() != h.records[i].lsn {
				t.Fatalf("start %d: the store opens with %v, lost LSN %d; want the list's %d", start, h.s.Err(), h.s.LostLSN(), h.records[i].lsn)
			}
			got, decided := h.peerState(0, 1)
			hold := []ChunkPeer{{Chunk: b, Whole: v, Logged: v}}
			replies := []peerReply{{disk: 1, decided: 4, chunks: hold},
				{disk: 2, decided: decided, lost: h.s.LostPG(testPool, 0, 1), chunks: got, images: h.s.Images(testPool, 0, 1, got, nil)}}
			keep(&PGEntry{Interval: 5, Activated: 4, Members: upMembers(1, 2)}, replies, nil, nil, replicaPlants{})
			if listed := slices.ContainsFunc(replies[1].list, func(c ChunkVersion) bool { return c.Chunk == b }); listed == ends {
				t.Errorf("markerEndsDoubt %v, start %d: the disk reports %+v, decided %d, and is listed for b: %v", ends, start, got, decided, listed)
			}
		}
	}
}
