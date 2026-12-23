package chunkstore

import (
	"bytes"
	"errors"
	"math"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

func (h *harness) gated(c core.ChunkID, off uint32, data []byte, interval uint32) uint64 {
	return h.gatedAt(c, off, data, interval, 0)
}

func (h *harness) gatedAt(c core.ChunkID, off uint32, data []byte, interval uint32, epoch uint64) uint64 {
	id := h.change(c)
	h.send(id, change{c: c, off: off, n: uint32(len(data)), data: data, epoch: epoch})
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: off, Len: uint32(len(data)), Buf: h.writeBuf(off, data), Interval: interval, Epoch: epoch, Gated: true}, &h.out)
	h.take()
	return id
}

func (h *harness) commit(c core.ChunkID, v uint64) {
	var id uint64
	if ci, ok := h.s.chunkOf[PoolChunk{testPool, c}]; ok {
		for _, oi := range h.s.chunks[ci].pending {
			if o := &h.s.ops[oi]; o.req.Gated && o.version == v {
				id = o.req.ID
			}
		}
	}
	h.s.Commit(&h.ctx, testPool, c, id, &h.out)
	h.take()
}

func TestVersionsAreNumberedFromTheInterval(t *testing.T) {
	const top = math.MaxUint32
	for _, tc := range []struct {
		newest   uint64
		interval uint32
		want     uint64
	}{
		{0, 7, MakeVersion(7, 1)},
		{MakeVersion(7, 5), 7, MakeVersion(7, 6)},
		{MakeVersion(6, 9), 7, MakeVersion(7, 1)},
		{MakeVersion(9, 4), 10, MakeVersion(10, 1)},
		{MakeVersion(7, top-3), 7, MakeVersion(7, top-2)},
		{MakeVersion(7, top), 7, 0},
		{MakeVersion(8, 1), 7, 0},
	} {
		got, ok := intervalVersion(tc.newest, tc.interval)
		if got != tc.want || ok != (tc.want != 0) {
			t.Errorf("after %#x in interval %d: %#x %v, want %#x", tc.newest, tc.interval, got, ok, tc.want)
		}
	}
	if MakeVersion(1, top) >= MakeVersion(2, 1) {
		t.Fatal("1.(2^32-1) does not order below 2.1")
	}
}

func TestAGatedWriteIsMappedOnlyOnceCommitted(t *testing.T) {
	h := newHarness(t, testConfig())
	base := h.sync(h.write(chunkC, 0, bytes.Repeat([]byte{1}, core.BlockSize), 0))
	w := h.gated(chunkC, 100, []byte{9, 9}, 7)
	h.settle()
	if _, ok := h.replies[w]; ok {
		t.Fatal("a gated write was answered before its commit")
	}
	pg := core.PGIndexOf(chunkC.Hash(), 4)
	if g := h.s.Gated(testPool, 4); g[pg] != 1 {
		t.Fatalf("PG %d counts %v gated writes before the commit, want 1", pg, g)
	}
	lg, ok := h.durableAt[w]
	if !ok || lg.Err != nil || lg.Version != MakeVersion(7, 1) {
		t.Fatalf("logged %+v %v, want 7.1", lg, ok)
	}
	merged := h.ordered[w]
	if len(merged) != core.BlockSize || merged[0] != 1 || merged[100] != 9 || merged[102] != 1 {
		t.Fatalf("ordered blocks not merged on the base: % x", merged[:104])
	}
	if got := h.readNow(chunkC, 100, 2); !bytes.Equal(got, []byte{1, 1}) {
		t.Fatalf("read before the commit returns % x, want the committed bytes", got)
	}
	if r := h.readAt(chunkC, 0, 1, lg.Version); h.settleReply(r).Err == nil {
		t.Fatal("at_ver of a pending version was served")
	}
	h.commit(chunkC, lg.Version)
	h.settle()
	if v := h.ok(w); v != lg.Version {
		t.Fatalf("answered %#x, want %#x", v, lg.Version)
	}
	if g := h.s.Gated(testPool, 4); g[pg] != 0 {
		t.Fatalf("PG %d counts %v gated writes after the commit, want 0", pg, g)
	}
	if got := h.readNow(chunkC, 99, 4); !bytes.Equal(got, []byte{1, 9, 9, 1}) {
		t.Fatalf("read after the commit returns % x", got)
	}
	if base == lg.Version {
		t.Fatal("no new version")
	}
}

func (h *harness) settleReply(id uint64) Reply {
	h.t.Helper()
	h.settle()
	r := h.reply(id)
	if r.Buf != core.NoBuf {
		h.pool.Free(r.Buf)
	}
	return r
}

// Commits that arrive out of version order are still mapped in version order; the mapOnCommit
// plant maps them as they arrive and leaves the older version's bytes in the index.
func TestCommitsAreMappedInVersionOrder(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		h := newHarness(t, testConfig())
		h.s.plant.mapOnCommit = plant
		if plant {
			h.inv.Off(invMove)
			h.inv.Off(invReads)
		}
		w1 := h.gated(chunkC, 0, []byte{1}, 3)
		w2 := h.gated(chunkC, 0, []byte{2}, 3)
		h.settle()
		h.commit(chunkC, h.durableAt[w2].Version)
		h.commit(chunkC, h.durableAt[w1].Version)
		h.settle()
		h.ok(w1)
		h.ok(w2)
		got := h.readNow(chunkC, 0, 1)[0]
		if plant != (got != 2) {
			t.Fatalf("plant %v: reads %d after both commits", plant, got)
		}
	}
}

func (h *harness) settleChunk(c core.ChunkID, keep uint64) {
	if _, err := h.s.Settle(&h.ctx, testPool, c, keep, &h.out); err != nil {
		h.t.Fatal(err)
	}
	h.changed = true
	if h.bytes != nil {
		h.bytes.settle(c, keep)
	}
	h.take()
	h.settle()
}

func TestADroppedWriteIsNeverMappedNorMergedOn(t *testing.T) {
	h := newHarness(t, testConfig())
	base := h.sync(h.write(chunkC, 0, []byte{1, 1, 1}, 0))
	w1 := h.gated(chunkC, 0, []byte{5}, 4)
	w2 := h.gated(chunkC, 1, []byte{6}, 4)
	h.settle()
	h.settleChunk(chunkC, base)
	for _, w := range []uint64{w1, w2} {
		if r := h.reply(w); !errors.Is(r.Err, ErrDropped) {
			t.Fatalf("dropped write answered %+v", r)
		}
	}
	w3 := h.gated(chunkC, 2, []byte{7}, 5)
	h.settle()
	if got := h.ordered[w3][:3]; !bytes.Equal(got, []byte{1, 1, 7}) {
		t.Fatalf("a write after the drop merged on % x, want the committed bytes", got)
	}
	if v := h.durableAt[w3].Version; v != MakeVersion(5, 1) {
		t.Fatalf("the next version is %#x, want 5.1", v)
	}
	h.commit(chunkC, h.durableAt[w3].Version)
	h.settle()
	if got := h.readNow(chunkC, 0, 3); !bytes.Equal(got, []byte{1, 1, 7}) {
		t.Fatalf("reads % x", got)
	}
}

func TestASpentCounterRefusesTheWrite(t *testing.T) {
	h := newHarness(t, testConfig())
	id := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 0, Len: core.BlockSize, Buf: h.writeBuf(0, make([]byte, core.BlockSize)), Version: MakeVersion(7, math.MaxUint32)}, &h.out)
	h.take()
	h.sync(id)
	w := h.gated(chunkC, 0, []byte{2}, 7)
	h.settle()
	if r := h.reply(w); !errors.Is(r.Err, ErrCounter) {
		t.Fatalf("answered %+v, want ErrCounter", r)
	}
	if _, ok := h.ordered[w]; ok {
		t.Fatal("a refused write was ordered")
	}
	w = h.gated(chunkC, 0, []byte{2}, 8)
	h.settle()
	if v := h.durableAt[w].Version; v != MakeVersion(8, 1) {
		t.Fatalf("got %#x in interval 8", v)
	}
	h.commit(chunkC, MakeVersion(8, 1))
	h.settle()
}

func TestAMemberLogsThePrimarysVersionsAndEdges(t *testing.T) {
	h := newHarness(t, testConfig())
	buf := h.writeBuf(0, bytes.Repeat([]byte{4}, 2*core.BlockSize))
	id := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 0, Len: 2 * core.BlockSize, Buf: buf, Version: MakeVersion(5, 2)}, &h.out)
	h.take()
	if v := h.sync(id); v != MakeVersion(5, 2) {
		t.Fatalf("logged %#x", v)
	}
	if h.s.Newest(testPool, chunkC) != MakeVersion(5, 2) {
		t.Fatalf("newest %#x", h.s.Newest(testPool, chunkC))
	}
	edge := h.writeBuf(0, bytes.Repeat([]byte{8}, core.BlockSize))
	id = h.change(chunkC)
	h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 100, Len: 2*core.BlockSize - 100, Buf: edge, Version: MakeVersion(5, 3)}, &h.out)
	h.take()
	h.sync(id)
	got := h.readNow(chunkC, 0, 2*core.BlockSize)
	if got[0] != 8 || got[core.BlockSize-1] != 8 || got[core.BlockSize] != 0 {
		t.Fatalf("punch with a sent edge reads % x ... % x", got[:2], got[core.BlockSize-1:core.BlockSize+1])
	}
	id = h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 0, Len: 1, Buf: h.writeBuf(0, []byte{1}), Version: MakeVersion(5, 3)}, &h.out)
	h.take()
	h.settle()
	if r := h.reply(id); !errors.Is(r.Err, ErrVersion) {
		t.Fatalf("a version not above the newest answered %+v", r)
	}
}

func TestAWriteOfAnOlderIncarnationIsFencedWhenOrdered(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, []byte{1}, 0))
	h.s.SeeIncarnation(9, 100)
	ok := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: ok, Chunk: chunkC, Off: core.BlockSize, Len: core.BlockSize, Buf: h.writeBuf(0, make([]byte, core.BlockSize)), Session: 9, Incarnation: 100}, &h.out)
	h.take()
	held := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: held, Chunk: chunkC, Off: 6, Len: 1, Buf: h.writeBuf(6, []byte{3}), Session: 9, Incarnation: 100}, &h.out)
	h.take()
	h.s.SeeIncarnation(9, 101)
	h.settle()
	h.ok(ok)
	if r := h.reply(held); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a write queued behind a base read when a newer incarnation came answered %+v", r)
	}
}

// A session table naming a live session's newer incarnation fences the older one's writes, a
// write queued before it came included, though the store never saw the newer incarnation's hello.
func TestATableIncarnationFencesTheOlderIncarnationsWrites(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, []byte{1}, 0))
	h.s.SetSessions(SessionTable{Version: 1, Next: 10, Live: []uint64{9}, Incs: []uint64{100}})
	h.s.SeeIncarnation(9, 100)
	ok := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: ok, Chunk: chunkC, Off: core.BlockSize, Len: core.BlockSize, Buf: h.writeBuf(0, make([]byte, core.BlockSize)), Session: 9, Incarnation: 100}, &h.out)
	h.take()
	held := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: held, Chunk: chunkC, Off: 6, Len: 1, Buf: h.writeBuf(6, []byte{3}), Session: 9, Incarnation: 100}, &h.out)
	h.take()
	h.s.SetSessions(SessionTable{Version: 2, Next: 10, Live: []uint64{9}, Incs: []uint64{101}})
	h.settle()
	h.ok(ok)
	if r := h.reply(held); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a write of incarnation 100 queued when the table named 101 answered %+v", r)
	}
}

func TestAWriteOfAFencedSessionOrNoIncarnationIsRefusedWhenOrdered(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, []byte{1}, 0))
	h.s.SeeIncarnation(9, 1)
	zero := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: zero, Chunk: chunkC, Off: core.BlockSize, Len: core.BlockSize, Buf: h.writeBuf(0, make([]byte, core.BlockSize)), Session: 9}, &h.out)
	h.take()
	held := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: held, Chunk: chunkC, Off: 6, Len: 1, Buf: h.writeBuf(6, []byte{3}), Session: 9, Incarnation: 1}, &h.out)
	h.take()
	h.s.SetSessions(SessionTable{Version: 1, Next: 10})
	h.settle()
	if r := h.reply(zero); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a write of incarnation 0 after incarnation 1 answered %+v", r)
	}
	if r := h.reply(held); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a write queued when its session was fenced answered %+v", r)
	}
}

func TestAnEmptySessionTableKnowsNoSession(t *testing.T) {
	h := newHarness(t, testConfig())
	if f := h.s.Sessions(); !f.Newer(1) || f.Fenced(1) {
		t.Fatalf("a store's first table judges session 1: newer %v, fenced %v", f.Newer(1), f.Fenced(1))
	}
}

func TestAStoreKeepsItsNewerSessionTable(t *testing.T) {
	h := newHarness(t, testConfig())
	h.s.SetSessions(SessionTable{Version: 2, Next: 4})
	h.s.SetSessions(SessionTable{Version: 1, Next: 4, Live: []uint64{3}})
	id := h.change(chunkC)
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: 1, Buf: h.writeBuf(0, []byte{1}), Session: 3, Incarnation: 1}, &h.out)
	h.take()
	h.settle()
	if r := h.reply(id); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a write of session 3, which version 2 fenced, after version 1 came: %+v", r)
	}
}

func TestAMemberServesOnlyFrozenVersions(t *testing.T) {
	h := newHarness(t, testConfig())
	v := h.sync(h.write(chunkC, 0, []byte{1}, 0))
	id := h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 0, Len: 1, FrozenOnly: true}, &h.out)
	h.take()
	if r := h.settleReply(id); !errors.Is(r.Err, ErrNoVersion) {
		t.Fatalf("a member's live read answered %+v", r)
	}
	id = h.id()
	h.s.Read(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Off: 0, Len: 1, FrozenOnly: true, HasVer: true, Ver: v}, &h.out)
	h.take()
	if r := h.settleReply(id); !errors.Is(r.Err, ErrNoVersion) {
		t.Fatalf("a member's read at its newest version, not frozen, answered %+v", r)
	}
}

// A dropped gated write that froze epoch 1 gives the freeze back: the next write at epoch 1 freezes 1.1 again before it overwrites block 0.
func TestADroppedVersionGivesBackItsFreeze(t *testing.T) {
	h := newHarness(t, testConfig())
	base := h.sync(h.write(chunkC, 0, []byte{1}, 0))
	dropped := h.gatedAt(chunkC, 0, []byte{2}, 1, 1)
	h.settle()
	h.settleChunk(chunkC, base)
	if r := h.reply(dropped); !errors.Is(r.Err, ErrDropped) {
		t.Fatalf("the dropped write answered %+v", r)
	}
	w := h.gatedAt(chunkC, 0, []byte{3}, 2, 1)
	h.settle()
	h.commit(chunkC, h.durableAt[w].Version)
	h.settle()
	h.ok(w)
	if v, ok := h.s.Index().FrozenAt(testPool, chunkC, 1); !ok || v != base {
		t.Fatalf("epoch 1 froze %#x %v, want %#x", v, ok, base)
	}
	if got := h.block(chunkC, 0, 1); got[0] != 1 {
		t.Fatalf("epoch 1 reads %d", got[0])
	}
}

// Peering's decision on a chunk with 4.1 to 4.3 pending keeps 4.2: 4.1 and 4.2 are mapped, 4.3 is dropped, and the next interval's first write merges on 4.2.
func TestSettleMapsTheKeptVersionsAndDropsTheRest(t *testing.T) {
	h := newHarness(t, testConfig())
	w1 := h.gated(chunkC, 0, []byte{1}, 4)
	w2 := h.gated(chunkC, 1, []byte{2}, 4)
	w3 := h.gated(chunkC, 2, []byte{3}, 4)
	h.settle()
	h.settleChunk(chunkC, MakeVersion(4, 2))
	if v := h.ok(w2); v != MakeVersion(4, 2) {
		t.Fatalf("kept 4.2 answered %#x", v)
	}
	h.ok(w1)
	if r := h.reply(w3); !errors.Is(r.Err, ErrDropped) {
		t.Fatalf("dropped 4.3 answered %+v", r)
	}
	if got := h.readNow(chunkC, 0, 3); !bytes.Equal(got, []byte{1, 2, 0}) {
		t.Fatalf("reads % x", got)
	}
	w := h.gated(chunkC, 3, []byte{4}, 5)
	h.settle()
	if got, v := h.ordered[w][:4], h.durableAt[w].Version; !bytes.Equal(got, []byte{1, 2, 0, 4}) || v != MakeVersion(5, 1) {
		t.Fatalf("the next write is %#x, merged on % x", v, got)
	}
}

// A member's 3.1 and 3.2 wait for write admission, and 3.1 then fails before it is logged, the pool too full to cut it into records: 3.2 is refused, never logged without 3.1.
func TestAMemberNeverLogsAVersionAfterOneThatFailed(t *testing.T) {
	h := newHarness(t, testConfig())
	other := core.ChunkID{Volume: 1, Inode: 7, Index: 4}
	h.gated(other, 0, []byte{1}, 3)
	h.settle()
	oi := h.s.chunkOf[PoolChunk{testPool, other}]
	h.s.adm.held, h.s.chunks[oi].held = []int32{oi}, true
	n := int(h.s.maxWrite) + 1
	if n >= core.BlocksPerChunk {
		t.Fatalf("a write of %d blocks is one item", n)
	}
	member := func(v uint64, blocks int) uint64 {
		id := h.id()
		h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: uint32(blocks) * core.BlockSize, Buf: h.writeBuf(0, make([]byte, blocks*core.BlockSize)), Version: v}, &h.out)
		h.take()
		return id
	}
	first, next := member(MakeVersion(3, 1), n), member(MakeVersion(3, 2), 1)
	var hog []core.IOBuf
	for {
		b, err := h.pool.Alloc(core.BlockSize)
		if err != nil {
			break
		}
		hog = append(hog, b)
	}
	h.s.adm.heldHead, h.s.chunks[oi].held = 1, false
	h.s.OnEvent(&h.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &h.out)
	h.take()
	for _, b := range hog {
		h.pool.Free(b)
	}
	h.settle()
	if r := h.reply(first); r.Err == nil {
		t.Fatalf("3.1 answered %+v with the pool full", r)
	}
	if r := h.reply(next); r.Err == nil {
		t.Fatalf("3.2 answered %+v after 3.1 failed", r)
	}
}

// A gated write that fails with none of its items durable leaves the chunk at its version: its primary may have sent that version to members, so it is never handed out again with other bytes.
func TestAFailedGatedWriteKeepsItsVersion(t *testing.T) {
	h := newHarness(t, testConfig())
	ci := h.s.chunkSlot(testPool, chunkC)
	oi := h.s.newOp(opWrite, Request{Pool: testPool, Chunk: chunkC, Gated: true, Interval: 4})
	o := &h.s.ops[oi]
	v := MakeVersion(4, 1)
	o.chunk, o.version, o.left = ci, v, 1
	o.items = append(o.items, item{entry: disklog.WriteEntry(testPool, chunkC, v, 0, 1)})
	cs := &h.s.chunks[ci]
	cs.version = v
	cs.pending = append(cs.pending, oi)
	h.s.itemFailed(&h.ctx, oi, 0, disklog.ErrNoSpace, &h.out)
	h.take()
	if cs.version != v {
		t.Fatalf("chunk at %#x after 4.1 failed, want 4.1", cs.version)
	}
}

// failing orders version v of chunkC as a primary does, its writer entry logged and its data yet to resolve, and returns its op.
func (h *harness) failing(v uint64) int32 {
	h.t.Helper()
	writer := disklog.WriterEntry(testPool, chunkC, v, 1, 7, 1, 5, 5)
	if _, err := h.s.log.Submit(&h.ctx, disklog.Hot, disklog.Item{Entry: writer}, &h.s.lout); err != nil {
		h.t.Fatal(err)
	}
	ci := h.s.chunkSlot(testPool, chunkC)
	cs := &h.s.chunks[ci]
	oi := h.s.newOp(opWrite, Request{ID: h.id(), Pool: testPool, Chunk: chunkC, Gated: true, Interval: intervalOf(v)})
	o := &h.s.ops[oi]
	o.chunk, o.prevVer, o.version, o.left = ci, cs.version, v, 2
	o.items = append(o.items, item{entry: writer}, item{entry: disklog.WriteEntry(testPool, chunkC, v, 1, 1)})
	cs.version = v
	cs.pending = append(cs.pending, oi)
	return oi
}

// resolve has the writer entry of failing's op durable, the last of its records.
func (h *harness) resolve(oi int32) {
	o := &h.s.ops[oi]
	o.items[0].state = itemDurable
	if h.s.itemDone(oi, &h.out) {
		h.s.mapResolved(&h.ctx, o.chunk, &h.out)
	}
	h.take()
	h.settle()
}

// The records of a primary's 4.2 resolve one by one: its data finds no free segment while its writer entry is still in a
// round. The next write or punch of the chunk comes before that entry resolves, with room in the log again, or waited for
// write admission since before the failure. The disk reports no version above 4.1 whole, as it lacks 4.2's blocks: peering
// would keep them on its word. Nor does it after a restart, which finds 4.2's request logged and does not take it for applied.
func TestAPrimarysDiskIsNotWholePastAVersionItFailed(t *testing.T) {
	t.Parallel()
	other := core.ChunkID{Volume: 1, Inode: 7, Index: 4}
	for _, next := range []string{"write", "punch", "write held in admission"} {
		h := newHarness(t, testConfig())
		kept := h.gated(chunkC, 0, fill(core.BlockSize, 1), 4)
		h.settle()
		h.commit(chunkC, MakeVersion(4, 1))
		h.settle()
		if v := h.ok(kept); v != MakeVersion(4, 1) {
			t.Fatalf("the first write answered %#x", v)
		}
		oi := h.failing(MakeVersion(4, 2))
		var id uint64
		held := next == "write held in admission"
		if held {
			h.gated(other, 0, []byte{1}, 4)
			ho := h.s.chunkOf[PoolChunk{testPool, other}]
			h.s.adm.held, h.s.chunks[ho].held = []int32{ho}, true
			id = h.gated(chunkC, 2*core.BlockSize, fill(core.BlockSize, 3), 4)
			if h.replied(id) || !h.s.chunks[h.s.ops[oi].chunk].held {
				t.Fatal("the write does not wait for admission")
			}
			h.s.itemFailed(&h.ctx, oi, 1, disklog.ErrNoSpace, &h.out)
			h.s.adm.heldHead, h.s.chunks[ho].held = 1, false
			h.s.OnEvent(&h.ctx, &core.Event{Kind: core.EvTimer, Timer: AdmitTimer}, &h.out)
			h.take()
			h.settle()
			h.commit(other, MakeVersion(4, 1))
		} else {
			h.s.itemFailed(&h.ctx, oi, 1, disklog.ErrNoSpace, &h.out)
			h.take()
			if next == "write" {
				id = h.gated(chunkC, 2*core.BlockSize, fill(core.BlockSize, 3), 4)
			} else {
				id = h.id()
				h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: chunkC, Len: core.BlockSize, Interval: 4, Gated: true}, &h.out)
				h.take()
			}
		}
		h.resolve(oi)
		if got := h.s.Whole(testPool, chunkC); got != MakeVersion(4, 1) {
			t.Fatalf("%s: the disk reports %#x whole without 4.2's blocks", next, got)
		}
		if r := h.reply(id); statusOf(r.Err) != StatusRefused {
			t.Fatalf("%s: after 4.2 it answered %+v, want refused, to be sent again", next, r)
		}
		restart(h)
		if got := h.s.Whole(testPool, chunkC); got != MakeVersion(4, 1) {
			t.Fatalf("%s: restarted, the disk reports %#x whole without 4.2's blocks", next, got)
		}
		h.sync(h.persist(0, 1, 5, nil))
		h.settleChunk(chunkC, MakeVersion(4, 2))
		if got, _ := h.s.Index().Resent(testPool, chunkC, 1, 7, 1, 5); got != 0 {
			t.Fatalf("%s: restarted, the disk takes 4.2's request for applied as %#x", next, got)
		}
	}
}

// Interval 5's 5.1 fails, and then the data of 4.1, whose writer entry was still in a round: the chunk's next write in
// interval 5 is refused all the same.
func TestAnOlderIntervalsLateFailureLeavesTheNewersNoted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, testConfig())
	old, failed := h.failing(MakeVersion(4, 1)), h.failing(MakeVersion(5, 1))
	h.s.itemFailed(&h.ctx, failed, 1, disklog.ErrNoSpace, &h.out)
	h.s.itemFailed(&h.ctx, old, 1, disklog.ErrNoSpace, &h.out)
	h.take()
	next := h.gated(chunkC, 2*core.BlockSize, fill(core.BlockSize, 3), 5)
	h.resolve(old)
	h.resolve(failed)
	if got := h.s.Whole(testPool, chunkC); got != 0 {
		t.Fatalf("the disk reports %#x whole without 5.1's blocks", got)
	}
	if r := h.reply(next); statusOf(r.Err) != StatusRefused {
		t.Fatalf("the write after 5.1 answered %+v, want refused, to be sent again", r)
	}
}

// Settle refuses a chunk whose gated write has a record neither durable nor failed, settling nothing, and settles it once the record is durable.
func TestSettleWaitsForTheChunksWritesToResolve(t *testing.T) {
	h := newHarness(t, testConfig())
	w := h.gated(chunkC, 0, []byte{1}, 4)
	if _, err := h.s.Settle(&h.ctx, testPool, chunkC, MakeVersion(4, 1), &h.out); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("Settle with 4.1 in flight: %v", err)
	}
	h.take()
	h.settle()
	if r, ok := h.replies[w]; ok {
		t.Fatalf("4.1 answered %+v before a Settle took", r)
	}
	h.settleChunk(chunkC, MakeVersion(4, 1))
	if v := h.ok(w); v != MakeVersion(4, 1) {
		t.Fatalf("answered %#x", v)
	}
}

// The index rebuilds while 4.1 is durable and not committed. The rebuilt index maps 4.1, as a restart's would, so the store answers 4.1 in doubt, and a late commit maps nothing twice.
func TestARebuildLeavesAPendingGatedWriteInDoubt(t *testing.T) {
	h := newHarness(t, testConfig())
	h.inv.Off(invReads)
	h.sync(h.write(chunkC, 0, []byte{1}, 0))
	w := h.gated(chunkC, 0, []byte{9}, 4)
	h.settle()
	h.s.indexBroken(&h.ctx, lsm.ErrCheck, &h.out)
	h.s.pump(&h.ctx, &h.out)
	h.take()
	h.settle()
	if r, ok := h.replies[w]; !ok || !errors.Is(r.Err, ErrInDoubt) || r.Version != MakeVersion(4, 1) {
		t.Fatalf("4.1 answered %+v %v after the rebuild, want in doubt", r, ok)
	}
	h.commit(chunkC, MakeVersion(4, 1))
	h.settle()
}

// A punch of a shard's purger is fenced once a newer term's punch arrived, whatever the session
// table says: the table names no purger, so its punches wait for no newer table and are fenced
// by none (the purge model's PurgerTermFence).
func TestAPunchOfAnOlderPurgerTermIsFencedWhenOrdered(t *testing.T) {
	h := newHarness(t, testConfig())
	h.sync(h.write(chunkC, 0, fill(3*core.BlockSize, 1), 0))
	h.s.SetSessions(SessionTable{Version: 1, Next: 10})
	purger := PurgerSession(7)
	if h.s.Sessions().Newer(purger) || h.s.Sessions().Fenced(purger) {
		t.Fatal("the session table counts a purger's session among its own")
	}
	h.s.SeeIncarnation(purger, 4)
	cur := h.change(chunkC)
	h.send(cur, change{c: chunkC, off: core.BlockSize, n: core.BlockSize})
	h.s.Punch(&h.ctx, Request{Pool: testPool, ID: cur, Chunk: chunkC, Off: core.BlockSize, Len: core.BlockSize, Session: purger, Incarnation: 4}, &h.out)
	h.take()
	h.sync(cur)
	old := h.change(chunkC)
	h.send(old, change{c: chunkC, n: core.BlockSize})
	h.s.Punch(&h.ctx, Request{Pool: testPool, ID: old, Chunk: chunkC, Off: 0, Len: core.BlockSize, Session: purger, Incarnation: 3}, &h.out)
	h.take()
	h.settle()
	if r := h.reply(old); !errors.Is(r.Err, ErrFenced) {
		t.Fatalf("a punch of term 3 after term 4's answered %+v", r)
	}
}

// A purge run again after a crash punches chunks it already deleted, and chunks below alloc_end
// that were never written: each punch succeeds (the purge model's RerunSafe). Planted, a punch of
// a chunk with no entry fails (neg-missing-punch-fails).
func TestAPurgeRunAgainPunchesMissingChunks(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		h := newHarness(t, testConfig())
		h.s.plant.missingPunchFails = plant
		h.sync(h.write(chunkC, 0, fill(3*core.BlockSize, 1), 0))
		h.sync(h.punch(chunkC, 0, core.ChunkSize, 0))
		again := h.punch(chunkC, 0, core.ChunkSize, 0)
		never := h.punch(core.ChunkID{Volume: 1, Inode: 7, Index: 4}, 0, core.ChunkSize, 0)
		h.settle()
		if r := h.reply(again); r.Err != nil {
			t.Fatalf("plant %v: a whole punch of a deleted chunk answered %+v", plant, r)
		}
		if r := h.reply(never); (r.Err != nil) != plant {
			t.Fatalf("plant %v: a whole punch of a chunk never written answered %+v", plant, r)
		}
	}
}
