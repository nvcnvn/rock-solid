package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// A healthy PG's writes since its last decision are all held at replay, so placing one must not look at the others: a
// restart's replay ran quadratic in them, on the core that also serves the node.
func TestReplayPlacesAHeldWriteWithoutLookingAtTheOthers(t *testing.T) {
	t.Parallel()
	const writes = 1000
	h := newHarnessOn(t, testConfig(), disklog.Geometry{SegmentBlocks: 64, SegmentCount: 256})
	h.sync(h.persist(0, 1, 2, nil))
	data := fill(core.BlockSize, 0x11)
	for i := range uint32(writes) {
		h.sync(h.writeReq(chunk(i%(writes/2)), 0, data, Request{Interval: 2}))
	}
	h.inv.Off(invReads)
	h.inv.Off(invReplay)
	restart(h)
	if held := h.s.Gated(testPool, 1)[0]; held != writes {
		t.Fatalf("replay held %d writes, want all %d", held, writes)
	}
	if steps := h.s.heldSteps; steps > 4*writes {
		t.Errorf("replay looked at held writes %d times to place %d", steps, writes)
	}
}

// Nor may the end of a refill, which maps the refill's own records, look at the writes replay holds.
func TestReplayEndsARefillWithoutLookingAtTheHeldWrites(t *testing.T) {
	t.Parallel()
	const writes, refills = 600, 60
	h := newHarnessOn(t, testConfig(), disklog.Geometry{SegmentBlocks: 64, SegmentCount: 256})
	for _, i := range []string{invReads, invReplay, invAcked, invVersions} {
		h.inv.Off(i)
	}
	h.bytes = nil
	h.s.SetSessions(SessionTable{Next: 1})
	var list []ChunkVersion
	for i := range uint32(refills) {
		list = append(list, ChunkVersion{Chunk: chunk(1000 + i), Version: MakeVersion(1, 1)})
	}
	slices.SortFunc(list, func(a, b ChunkVersion) int { return compareChunk(a.Chunk, b.Chunk) })
	h.sync(h.persist(0, 1, 2, list))
	data := fill(core.BlockSize, 0x11)
	for i := range uint32(writes) {
		h.sync(h.writeReq(chunk(i), 0, data, Request{Interval: 2}))
	}
	for _, l := range list {
		h.sync(h.recoverWrite(Request{Pool: testPool, Chunk: l.Chunk, HasVer: true, Ver: l.Version, Interval: 2, Buf: recoveryBuf(h, map[uint16]byte{0: 2, 1: 2})}))
	}
	restart(h)
	if held := h.s.Gated(testPool, 1)[0]; held != writes {
		t.Fatalf("replay held %d writes, want all %d", held, writes)
	}
	for _, l := range list {
		if ch, _ := h.s.ix.Chunk(testPool, l.Chunk); ch.Whole != l.Version || ch.Listed != 0 {
			t.Fatalf("a refilled chunk is %+v after the restart", ch)
		}
	}
	if steps := h.s.heldSteps; steps > 4*(writes+refills) {
		t.Errorf("replay looked at held records %d times, for %d writes and %d refills", steps, writes, refills)
	}
}
