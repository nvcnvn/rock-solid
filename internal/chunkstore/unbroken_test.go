package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// numbered is memberWrite of a write a client sent, whose entry naming the writer comes first in the log.
func (h *harness) numbered(c core.ChunkID, first, n uint16, version uint64, v byte) uint64 {
	h.t.Helper()
	buf, err := h.pool.Alloc(int(n) * core.BlockSize)
	if err != nil {
		h.t.Fatal(err)
	}
	copy(h.pool.Bytes(buf), fill(int(n)*core.BlockSize, v))
	id := h.id()
	h.changed = true
	h.s.Write(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: uint32(first) * core.BlockSize, Len: uint32(n) * core.BlockSize, Buf: buf,
		Version: version, PGs: 1, Session: 1, Incarnation: 1, Request: id, Oldest: id}, &h.out)
	h.take()
	return id
}

// A disk past a lost record reports a chunk it logged after the record whole only where its log shows that the record held
// nothing of the chunk. lose is a block of a chunk whose record is lost, and b the chunk reported.
func TestAChunkIsWholePastALostRecordOnlyWhereItsVersionsRunUnbroken(t *testing.T) {
	t.Parallel()
	a, b := core.ChunkID{Volume: 1, Inode: 7, Index: 1}, core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	v := MakeVersion
	type at struct {
		c     core.ChunkID
		block uint16
	}
	long := 3 * newRecoveryHarness(t).s.maxWrite // blocks, in three records
	for _, tc := range []struct {
		name string
		log  func(h *harness, lost func(at))
		want uint64
	}{
		{"another chunk's, before both of its writes", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
			h.sync(h.numbered(b, 1, 1, v(3, 2), 3))
		}, v(3, 2)},
		{"another chunk's, between its writes, over a version of an earlier interval", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 2, nil))
			h.sync(h.numbered(b, 0, 1, v(2, 7), 1))
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 1, 1, v(3, 2), 3))
		}, v(3, 2)},
		{"another chunk's, before a write of several records", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
		}, v(3, 1)},
		{"its first write", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
			lost(at{b, 0})
			h.sync(h.numbered(b, 1, 1, v(3, 2), 3))
		}, 0},
		{"its second write of three", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
			h.sync(h.numbered(b, 1, 1, v(3, 2), 3))
			lost(at{b, 1})
			h.sync(h.numbered(b, 2, 1, v(3, 3), 4))
		}, 0},
		{"the first part of its write", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
			lost(at{b, 0})
		}, 0},
		{"the middle of its write", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
			lost(at{b, long / 2})
		}, 0},
		{"the end of its write, a write over it after", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
			lost(at{b, long - 1})
			h.sync(h.numbered(b, 0, 1, v(3, 2), 3))
		}, 0},
		{"the end of its write, one with no writer that goes on from there after", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
			lost(at{b, long - 1})
			h.sync(h.memberWrite(b, 2*h.s.maxWrite, 1, v(3, 2), 3))
		}, 0},
		{"another chunk's before its write and the end of it", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 0, long, v(3, 1), 2))
			lost(at{b, long - 1})
		}, 0},
		{"any, no decision before it", func(h *harness, lost func(at)) {
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
		}, 0},
		{"any, a decision after it", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, nil))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.persist(0, 1, 4, nil))
			h.sync(h.numbered(b, 0, 1, v(4, 1), 2))
		}, 0},
		{"any, the chunk listed", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: b, Version: v(2, 1)}}))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
		}, 0},
		{"any, the chunk recovered after it", func(h *harness, lost func(at)) {
			h.sync(h.persist(0, 1, 3, []ChunkVersion{{Chunk: b, Version: v(2, 1)}}))
			h.sync(h.numbered(a, 0, 1, v(3, 1), 1))
			lost(at{a, 0})
			h.sync(h.recoverWrite(Request{Pool: testPool, Chunk: b, HasVer: true, Ver: v(2, 1), Interval: 3, Buf: recoveryBuf(h, map[uint16]byte{0: 0x77})}))
			h.sync(h.numbered(b, 0, 1, v(3, 1), 2))
		}, 0},
	} {
		h := newRecoveryHarness(t)
		var headers []core.LBA
		tc.log(h, func(l at) {
			x, ok := h.s.Index().Lookup(testPool, l.c, l.block)
			if !ok || x.Header == 0 {
				t.Fatalf("%s: no record of block %d", tc.name, l.block)
			}
			headers = append(headers, x.Header)
		})
		h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 7, Index: 3}, 0, 1, v(h.s.Decided(testPool, 0, 1)+1, 1), 9))
		for _, l := range headers {
			disklogtest.RotHeader(h.disk, l, 60, 1)
		}
		h.inv.Off(invReplay)
		h.inv.Off(invReads)
		h.inv.Off(invAcked)
		for restarts := range 2 {
			restart(h)
			if h.s.Err() != nil || h.s.LostLSN() == 0 {
				t.Fatalf("%s: the store opens with %v, lost LSN %d", tc.name, h.s.Err(), h.s.LostLSN())
			}
			got, _ := h.peerState(0, 1)
			for _, p := range got {
				if p.Chunk == b && (p.Whole != tc.want || (p.Doubt == 0) != (tc.want != 0)) {
					t.Errorf("%s, restart %d: reported %+v; want whole at %#x, in doubt only if that is 0", tc.name, restarts+1, p, tc.want)
				}
			}
		}
	}
}

// A chunk the index maps in part is not unbroken, whatever runs on after that version.
func TestAChunkMappedInPartIsNotUnbroken(t *testing.T) {
	t.Parallel()
	h := newRecoveryHarness(t)
	b := core.ChunkID{Volume: 1, Inode: 7, Index: 2}
	h.sync(h.persist(0, 1, 3, nil))
	h.sync(h.numbered(b, 0, 1, MakeVersion(3, 1), 2))
	if !h.s.unbroken(testPool, b, h.s.heldOf(PoolChunk{testPool, b}), true) {
		t.Fatal("a chunk of one whole write is broken")
	}
	ch, _ := h.s.ix.Chunk(testPool, b)
	ch.Whole = 0
	h.s.ix.putChunk(testPool, b, ch)
	if h.s.unbroken(testPool, b, h.s.heldOf(PoolChunk{testPool, b}), true) {
		t.Error("a chunk mapped in part is unbroken")
	}
}
