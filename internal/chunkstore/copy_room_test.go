package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A member takes a copy in, and reads then hold every other buffer of its pool. The copy is logged all the same: refusing it would end the PG's
// interval though the disk is well. A write longer than a log record goes to the log in several, a punch's two edges apart.
func TestACopyTakenInIsLoggedThoughNothingElseIsFree(t *testing.T) {
	const blocks = 200
	c := chunk(1)
	old, data := bytes.Repeat([]byte{9}, blocks*core.BlockSize), make([]byte, blocks*core.BlockSize)
	core.NewRand(1).Fill(data)
	punched := bytes.Clone(old)
	clear(punched[100 : len(punched)-100])
	edges := append(bytes.Clone(punched[:core.BlockSize]), punched[len(punched)-core.BlockSize:]...)
	for _, tc := range []struct {
		name      string
		call      func(*Store, *core.Context, Request, *Output)
		off, n    uint32
		buf, want []byte
	}{
		{"a long write", (*Store).Write, 0, uint32(len(data)), data, data},
		{"a punch of parts of two blocks", (*Store).Punch, 100, uint32(len(old)) - 200, edges, punched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, testConfig())
			h.sync(h.writeReq(c, 0, old, Request{Version: MakeVersion(1, 1)}))
			h.bytes = nil
			r := Request{Pool: testPool, ID: h.change(c), Chunk: c, Off: tc.off, Len: tc.n, Version: MakeVersion(1, 2), Buf: h.writeBuf(0, tc.buf)}
			var reads []core.IOBuf
			for b, err := h.pool.Alloc(core.BlockSize); err == nil; b, err = h.pool.Alloc(core.BlockSize) {
				reads = append(reads, b)
			}
			tc.call(h.s, &h.ctx, r, &h.out)
			h.take()
			h.settle()
			for _, b := range reads {
				h.pool.Free(b)
			}
			h.ok(r.ID)
			if !bytes.Equal(h.readNow(c, 0, uint32(len(old))), tc.want) {
				t.Error("the copy reads back other bytes")
			}
		})
	}
}

// Every disk is well. Clients write 4 MiB blocks to each and read beside them, a reader sending its next read once its last is answered. No member
// fails a copy, which would end its PG's interval.
func TestReadsBesideLongWritesEndNoInterval(t *testing.T) {
	const readers, blocks = 64, 32
	s := newRoomLoad(t, [3]uint32{1, 2, 3}, [3]uint32{2, 3, 4}, [3]uint32{3, 4, 1}, [3]uint32{4, 1, 2})
	for pg := range uint32(4) {
		s.add(pg, core.BlocksPerChunk, 13)
	}
	ids := make([]core.RequestID, 4*readers)
	start := s.s.Time()
	for ; s.s.Time() < start+60_000 && len(s.asks) == 0; s.run(4_000) {
		for i := range ids {
			if _, answered := s.cl.replies[ids[i]]; ids[i] != 0 && !answered {
				continue
			}
			pg := core.PGID{Pool: testPool, Index: uint32(i % 4)}
			s.nextID++
			ids[i] = s.nextID
			ev := core.Event{Kind: core.EvNetRecv, Peer: s.client}
			rd := Read{ID: ids[i], PG: s.pgFields(pg), Chunk: chunkIn(pg, 4, 0), Len: blocks * core.BlockSize}
			ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendRead(nil, &rd)))
			s.call(s.primary(pg), func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.OnEvent(ctx, &ev, out) })
		}
	}
	if len(s.asks) > 0 {
		t.Errorf("PG %d's interval ended %d ms into the run", s.asks[0].PG.Index, (s.s.Time()-start)/1000)
	}
}
