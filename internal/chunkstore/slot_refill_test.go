package chunkstore

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// Chunk a holds 2.1 whole in a slot and 2.2 over its blocks from 200 on. Interval 3 drops 2.2 and lists a for 2.1. Refills of a and b arrive at once,
// each of which would fit alone, and the disk fills up under a's: its first records, past block 200, are durable, and empty the slot. A replay maps 2.1
// in the slot, drops 2.2 and then has those first records alone, so until the replay floor passes them no other chunk may take the slot.
func TestASlotARefillCutShortEmptiedIsNotReused(t *testing.T) {
	t.Parallel()
	h := newHarnessOn(t, testConfig(), slotGeometry)
	for _, i := range []string{invReads, invReplay, invAcked, invVersions, invNoSpace} {
		h.inv.Off(i)
	}
	h.bytes = nil
	a, b := chunk(2), chunk(3)
	const cut, last = 200, core.BlocksPerChunk - 1
	h.sync(h.persist(0, 1, 2, nil))
	h.sync(h.memberWrite(a, 0, core.BlocksPerChunk, MakeVersion(2, 1), 0xaa))
	e, _ := h.s.Index().Lookup(testPool, a, 0)
	slot, _ := h.s.Index().slotOf(e)
	h.sync(h.memberWrite(a, cut, core.BlocksPerChunk-cut, MakeVersion(2, 2), 0xcc))
	need := h.s.log.CopyCost(core.BlocksPerChunk)
	for n := uint32(0); h.s.Log().FreeSegments() > 0; n++ {
		h.sync(h.memberWrite(chunk(100+n), 0, core.BlocksPerChunk, MakeVersion(2, 1), byte(n)))
	}
	for i := uint32(0); h.s.Log().WriteRoom() > need+need/2; i++ {
		h.sync(h.memberWrite(chunk(4), uint16(i%8)*100, 100, MakeVersion(2, 1+i), byte(i)))
	}
	h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: a, Version: MakeVersion(2, 1)}, {Chunk: b, Version: MakeVersion(2, 5)}}))
	refill := func(c core.ChunkID, v uint64, with byte) uint64 {
		data := map[uint16]byte{}
		for x := range uint16(core.BlocksPerChunk) {
			data[x] = with
		}
		return h.recoverWrite(Request{Pool: testPool, Chunk: c, Interval: 3, HasVer: true, Ver: v, Version: v, Buf: recoveryBuf(h, data)})
	}
	refill(b, MakeVersion(2, 5), 0xbb)
	id := refill(a, MakeVersion(2, 1), 0xaa)
	h.settle()
	if err := h.reply(id).Err; !errors.Is(err, disklog.ErrNoSpace) || h.s.Index().Live(slot) != 0 {
		t.Fatalf("the refill of a ends with %v and leaves %d blocks in the slot, want it cut short with none left", err, h.s.Index().Live(slot))
	}
	for v := uint32(1); v < 40; v++ {
		id := h.memberWrite(chunk(5), 0, core.BlocksPerChunk, MakeVersion(3, v), 0xee)
		h.settle()
		if x, _ := h.s.Index().Lookup(testPool, chunk(5), 0); h.reply(id).Err != nil || x.BlockLBA(0) == slot {
			break
		}
	}
	restart(h)
	h.sync(h.persist(0, 1, 4, nil))
	if x, ok := h.s.Index().Lookup(testPool, a, last); !ok || x.Version != MakeVersion(2, 1) {
		t.Fatalf("after the restart block %d of a is %+v, want 2.1's", last, x)
	}
	if got := h.block(a, last, 0)[0]; got != 0xaa {
		t.Errorf("the disk maps 2.1 at block %d of a, which holds %x, not aa", last, got)
	}
	h.checkSlots()
}
