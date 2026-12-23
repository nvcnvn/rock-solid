package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A decision whose image entry keeps a version replay held drops a member write above it that waits behind the held
// one, as a listing would (issue 165, seed 536870921222 of TestNoPGServesReadsFromTwoPrimaries: disk 3 held 1.17
// gated, took member write 1.18 behind it, persisted interval 5's image entry at 1.17, then mapped 1.18, and interval
// 9's peering kept 1.18):
//  1. The disk persists interval 4's decision of PG 0 and logs member write 5.1; it restarts, replay holding 5.1.
//  2. Member write 5.2 is logged behind it.
//  3. The disk persists interval 9's decision keeping the chunk at 5.1: an image entry while the store calls its copy
//     an image of 5.1, else a listing, as the replica does.
func TestAnImageEntryDropsAWriteWaitingBehindTheHeldVersionItKeeps(t *testing.T) {
	h := newRecoveryHarness(t)
	a := chunkIn(pg0, 2, 0)
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(5, 1), 1))
	restart(h)
	h.inv.Off(invUsage)
	h.inv.Off(invPools)
	h.inv.Off(invReads)
	h.memberWrite(a, 2, 1, MakeVersion(5, 2), 2)
	h.settle()
	kept := []ChunkVersion{{Chunk: a, Version: MakeVersion(5, 1)}}
	var list, image []ChunkVersion
	if isImageOf(h.s, a, MakeVersion(5, 1)) {
		image = kept
	} else {
		list = kept
	}
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 2, 9, list, image, &h.out)
	h.take()
	h.sync(id)
	peers, _ := h.peerState(0, 2)
	for _, p := range peers {
		if p.Chunk == a && (p.Listed && p.Kept != MakeVersion(5, 1) || !p.Listed && max(p.Whole, p.Logged) > MakeVersion(5, 1)) {
			t.Fatalf("after the decision keeping 5.1 the disk reports %+v: interval 9's peering may keep 5.2", p)
		}
	}
}

// A copy mapped at a version with a member write in flight above it is no image of that version: an image entry would
// leave the write to map above the kept version, so the decision lists the chunk.
//  1. The disk persists interval 4's decision of PG 0 and maps member write 4.1.
//  2. Member write 5.1 is in flight to the log.
//  3. The disk persists interval 9's decision keeping the chunk at 4.1: an image entry while the store calls its copy
//     an image of 4.1, else a listing, as the replica does.
func TestAMappedVersionBelowAWriteInFlightIsNoImage(t *testing.T) {
	h := newRecoveryHarness(t)
	a := chunkIn(pg0, 2, 0)
	h.changed = true
	h.sync(h.persist(0, 2, 4, nil))
	h.sync(h.memberWrite(a, 1, 1, MakeVersion(4, 1), 1))
	h.memberWrite(a, 2, 1, MakeVersion(5, 1), 2)
	kept := []ChunkVersion{{Chunk: a, Version: MakeVersion(4, 1)}}
	var list, image []ChunkVersion
	if isImageOf(h.s, a, MakeVersion(4, 1)) {
		image = kept
	} else {
		list = kept
	}
	id := h.id()
	h.s.Persist(&h.ctx, id, testPool, 0, 2, 9, list, image, &h.out)
	h.take()
	h.sync(id)
	peers, _ := h.peerState(0, 2)
	for _, p := range peers {
		if p.Chunk == a && (p.Listed && p.Kept != MakeVersion(4, 1) || !p.Listed && max(p.Whole, p.Logged) > MakeVersion(4, 1)) {
			t.Fatalf("after the decision keeping 4.1 the disk reports %+v: interval 9's peering may keep 5.1", p)
		}
	}
}

// isImageOf reports whether the store calls its copy of chunk c of PG 0 of 2 an image of version v, as it answers peering.
func isImageOf(s *Store, c core.ChunkID, v uint64) bool {
	ch, _ := s.ix.Chunk(testPool, c)
	return slices.Contains(s.Images(testPool, 0, 2, []ChunkPeer{{Chunk: c, Listed: ch.ListedIn != 0}}, nil), ChunkVersion{Chunk: c, Version: v})
}
