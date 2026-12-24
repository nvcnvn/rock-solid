package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Interval 3 was given up for chunk b, which two disks hold at one version with different bytes. Interval 4 takes disk 1's copy
// and lists disk 2, whose log holds the list and the decision's marker in two records. Before its refill disk 2 restarts past
// the lost record of the list alone. It then holds the version, lists nothing and has persisted the newest decision, as disk 1
// has. The next peering must list it again: it answers as lost, and disk 1 does not.
func TestReviewADiskThatLostItsListingIsListedAgain(t *testing.T) {
	h := newRecoveryHarness(t)
	b := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	v := MakeVersion(3, 1)
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, v, 2))
	h.sync(h.persist(0, 1, 4, []ChunkVersion{{Chunk: b, Version: v}}))
	h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 7, Index: 3}, 0, 1, MakeVersion(4, 1), 9))
	list, marker := -1, -1
	for i, r := range h.records {
		switch e := r.entries[0]; {
		case e.Kind == disklog.EntryMissing && len(r.entries) == 1:
			list = i
		case e.Kind == disklog.EntryDecision && e.Interval == 4:
			marker = i
		}
	}
	if list < 0 || marker != list+1 {
		t.Fatalf("the list lies in record %d, the marker in %d", list, marker)
	}
	x, _ := h.s.Index().Lookup(testPool, b, 0)
	magic, k := string(h.disk.Read(x.Header, 1)[:4]), 0
	var header core.LBA
	for l := x.Header; k < 2; l++ {
		if string(h.disk.Read(l, 1)[:4]) == magic {
			k, header = k+1, l
		}
	}
	h.disk.FlipBit(header, 60, 1)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	restart(h)
	if h.s.Err() != nil || h.s.LostLSN() != h.records[list].lsn {
		t.Fatalf("the store opens with %v, lost LSN %d; want the list's %d", h.s.Err(), h.s.LostLSN(), h.records[list].lsn)
	}
	got, decided := h.peerState(0, 1)
	images := h.s.Images(testPool, 0, 1, got, nil)
	replies := []peerReply{
		{disk: 1, decided: 4, chunks: []ChunkPeer{{Chunk: b, Whole: v, Logged: v}}},
		{disk: 2, decided: decided, lost: h.s.LostPG(testPool, 0, 1), chunks: got, images: images},
	}
	e := &PGEntry{Interval: 5, Activated: 4, Members: upMembers(1, 2), GiveUps: []GiveUp{{Interval: 3, Drop: true, Chunks: []core.ChunkID{b}}}}
	keep(e, replies, nil, nil, replicaPlants{})
	if len(replies[0].list) != 0 {
		t.Errorf("disk 1, whose copy was chosen, is listed: %+v", replies[0].list)
	}
	for _, c := range replies[1].list {
		if c.Chunk == b {
			return
		}
	}
	t.Errorf("disk 2 answers lost %v, decided %d, %+v, and is not listed: both copies stay, with different bytes", replies[1].lost, decided, got)
}
