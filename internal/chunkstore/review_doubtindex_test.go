package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Review (doubtdurable): a version in doubt outlives the mark recovery left on disk: once
// checkpoints since the restart pass the marked record and the cleaner may take its segment, a
// second restart before PG 0 decides reads the doubt from the index alone.
func TestReviewAVersionInDoubtSurvivesACheckpointPastItsMark(t *testing.T) {
	h := newRecoveryHarness(t)
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.memberWrite(a, 0, 1, MakeVersion(3, 1), 1))
	h.sync(h.memberWrite(b, 0, 1, MakeVersion(3, 2), 2))
	x, ok := h.s.Index().Lookup(testPool, b, 0)
	if !ok || x.LBA == 0 {
		t.Fatal("no mapping of b's block")
	}
	h.disk.StickyBad(x.LBA, x.LBA, sim.FailIO)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.oracle = nil
	restart(h)
	doubt := func(when string) {
		t.Helper()
		got, _ := h.peerState(0, 1)
		if !slices.ContainsFunc(got, func(p ChunkPeer) bool { return p.Chunk == b && p.Doubt == MakeVersion(3, 2) }) {
			t.Fatalf("%s: b not in doubt at 3.2: %+v", when, got)
		}
	}
	doubt("first restart")
	floor := h.s.Log().ReplayFloor()
	for i := uint32(1); h.s.Log().ReplayFloor() <= floor+200; i++ {
		if i == 2000 {
			t.Fatalf("replay floor %d after %d writes", h.s.Log().ReplayFloor(), i)
		}
		h.sync(h.memberWrite(a, uint16(i%8), 1, MakeVersion(4, i), byte(i)))
	}
	restart(h)
	if h.s.Err() != nil {
		t.Fatal(h.s.Err())
	}
	doubt("second restart past checkpoints")
}
