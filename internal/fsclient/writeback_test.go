package fsclient

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// granted is a node's grants holding blocks of pool p.
func granted(p core.PoolID, blocks uint64) *meta.GrantClient {
	g := &meta.GrantClient{}
	g.Buffer(p, 0, 0)
	b := meta.SessionBeat{Request: 1}
	g.Beat(&b)
	g.Answer(&meta.SessionAnswer{Request: 1, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: p, Grant: blocks}}})
	return g
}

func (h *mount) sync(op fuseproto.Opcode, ino, fh uint64) uint64 {
	return h.send(fuseproto.Request{Opcode: op, NodeID: ino, Fh: fh})
}

// Writes within the grant are acknowledged with nothing sent; a READ of them, an FSYNC and a write
// past the grant each send what is buffered first, as one chunk write marked granted, the last
// then buffered under the grant its flush gave back.
func TestWritesAreBufferedUnderTheGrantAndFlushedBeforeTheyAreNeeded(t *testing.T) {
	g := granted(0, 2)
	h := newMount(t, Config{Grants: g, WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	want := bytes.Repeat([]byte("abcdefghij"), 40)
	for off := 0; off < 300; off += 100 {
		h.ok(h.write(ino, fh, uint64(off), want[off:off+100]))
	}
	if len(h.data[ino]) != 0 {
		t.Fatalf("buffered writes reached the chunks: %d bytes", len(h.data[ino]))
	}
	if _, buffered, _ := g.Granted(0); buffered != 1 {
		t.Fatalf("three appends in one block charged %d blocks", buffered)
	}
	if got := h.read(ino, fh, 0, 300); !bytes.Equal(got, want[:300]) {
		t.Fatalf("a read of buffered bytes got %q", got)
	}
	h.ok(h.write(ino, fh, 300, want[300:]))
	h.held = true
	u := h.sync(fuseproto.OpFsync, ino, fh)
	if len(h.chunks) != 1 || !h.chunks[0].Granted || h.chunks[0].Off != 300 || len(h.chunks[0].Data) != 100 || len(h.sent) != 0 {
		t.Fatalf("an fsync sent %d Txns and chunk writes %+v, want one granted flush of [300, 400) first", len(h.sent), h.chunks)
	}
	h.held = false
	h.answerChunk(h.chunks[0])
	h.serve()
	h.ok(u)
	if a := h.attr(ino); a.Size != 400 || !bytes.Equal(h.data[ino], want) {
		t.Fatalf("after the fsync size %d, chunks %q", a.Size, h.data[ino])
	}
	if grant, buffered, _ := g.Granted(0); grant != 2 || buffered != 0 {
		t.Fatalf("after its flushes the grant holds %d of %d blocks buffered", buffered, grant)
	}

	block := make([]byte, core.BlockSize)
	h.ok(h.write(ino, fh, core.BlockSize, block))
	h.ok(h.write(ino, fh, 2*core.BlockSize, block))
	h.ok(h.write(ino, fh, 3*core.BlockSize, block))
	if len(h.data[ino]) != 3*core.BlockSize {
		t.Fatalf("a write past a 2-block grant left the chunks %d bytes long, want the 2 blocks before it flushed", len(h.data[ino]))
	}
	if _, buffered, _ := g.Granted(0); buffered != 1 {
		t.Fatalf("after a write past the grant flushed the rest %d blocks are buffered, want its 1", buffered)
	}
}

// Writes at scattered offsets that arrive together are in flight together, all but the last, which
// may be buffered: a write that cannot join the buffer waits for one flush, not for a flush of each
// write before it.
func TestScatteredWritesOfOneFileAreInFlightTogether(t *testing.T) {
	const depth = 32
	h := newMount(t, Config{Grants: granted(0, 1024), WriteBack: 1 << 24})
	ino, fh := h.create(meta.RootInode, "f")
	at := func(i int) uint64 { return uint64(i*37%64) * 2 * core.BlockSize }
	want := make([]byte, 128*core.BlockSize)
	h.ok(h.write(ino, fh, 0, want))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	put := func(i int) uint64 {
		b := bytes.Repeat([]byte{byte(i + 1)}, core.BlockSize)
		copy(want[at(i):], b)
		return h.write(ino, fh, at(i), b)
	}
	h.ok(put(0))
	h.held = true
	var writes []uint64
	for i := 1; i <= depth; i++ {
		writes = append(writes, put(i))
	}
	if len(h.chunks) != 1 || !h.chunks[0].Granted || len(h.sent) != 0 {
		t.Fatalf("%d Txns and chunk writes %+v, want the flush of the buffered block alone", len(h.sent), h.chunks)
	}
	flush := h.chunks[0]
	h.chunks = nil
	h.answerChunk(flush)
	h.serve()
	if len(h.chunks) < depth-1 {
		t.Fatalf("%d of %d writes in flight at once", len(h.chunks), depth)
	}
	h.held = false
	for _, c := range h.chunks {
		h.answerChunk(c)
	}
	h.serve()
	for _, u := range writes {
		h.ok(u)
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if !bytes.Equal(h.data[ino], want) {
		t.Fatal("other bytes stored after the fsync")
	}
}

// Sequential small writes that queue behind a chunk's flush, a raise or the flush of a grant that ran
// out take no more chunk writes than there are writes, and go together once the file is let go of.
func TestSequentialWritesQueuedBehindAFlushGoTogether(t *testing.T) {
	const queued = 64
	for _, c := range []struct {
		name   string
		blocks uint64
		start  uint64
		ready  bool
	}{
		{"chunk filled", 1 << 16, core.ChunkSize, true},
		{"raise", 1 << 16, core.ChunkSize, false},
		{"grant out", 1, 2 * core.BlockSize, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, Config{Grants: granted(0, c.blocks), WriteBack: 1 << 28})
			ino, fh := h.create(meta.RootInode, "f")
			block := make([]byte, core.BlockSize)
			if c.ready {
				h.ok(h.write(ino, fh, c.start+queued*core.BlockSize, block))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			}
			h.held = true
			first := h.write(ino, fh, c.start-core.BlockSize, block)
			var writes []uint64
			for i := range uint64(queued) {
				writes = append(writes, h.write(ino, fh, c.start+i*core.BlockSize, bytes.Repeat([]byte{byte(i + 1)}, core.BlockSize)))
			}
			rounds, sent := 0, 0
			for len(h.chunks)+len(h.sent)+len(h.reads) > 0 {
				chunks, txns, reads := h.chunks, h.sent, h.reads
				h.chunks, h.sent, h.reads = nil, nil, nil
				rounds, sent = rounds+1, sent+len(chunks)
				for _, w := range chunks {
					h.answerChunk(w)
				}
				for _, s := range txns {
					h.answerTxn(s)
				}
				for _, r := range reads {
					h.answerRead(r)
				}
				h.serve()
			}
			t.Logf("%d chunk writes in %d rounds", sent, rounds)
			h.held = false
			for _, u := range append(writes, first) {
				h.ok(u)
			}
			if sent > queued+1 || rounds > 6 {
				t.Errorf("%d queued writes took %d chunk writes in %d rounds", queued, sent, rounds)
			}
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			for i := range uint64(queued) {
				if h.data[ino][c.start+i*core.BlockSize] != byte(i+1) {
					t.Fatalf("write %d is not stored after the fsync", i)
				}
			}
		})
	}
}

// A write that fills its chunk is answered once the chunk is flushed.
func TestAWriteFillingItsChunkFlushesIt(t *testing.T) {
	g := granted(0, meta.WritebackBuffer)
	h := newMount(t, Config{Grants: g, WriteBack: 8 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	part := make([]byte, 1<<20)
	for off := uint64(0); off < core.ChunkSize; off += uint64(len(part)) {
		h.ok(h.write(ino, fh, off, part))
	}
	if len(h.data[ino]) != core.ChunkSize {
		t.Fatalf("a full chunk left %d bytes on the chunks", len(h.data[ino]))
	}
	if _, buffered, _ := g.Granted(0); buffered != 0 || h.m.wbBytes != 0 {
		t.Fatalf("after a full chunk's flush %d blocks and %d pool bytes stay buffered", buffered, h.m.wbBytes)
	}
}

// A failed flush drops the data and fails the next FLUSH or FSYNC of every handle open on the
// file with its errno, once each, one that waited for the flush included.
func TestAFailedFlushReachesEachHandleOnce(t *testing.T) {
	g := granted(0, 16)
	h := newMount(t, Config{Grants: g, WriteBack: 1 << 20})
	ino, a := h.create(meta.RootInode, "f")
	b, c := h.open(ino).Fh, h.open(ino).Fh
	h.ok(h.write(ino, a, 0, []byte("lost")))
	h.held = true
	u := h.sync(fuseproto.OpFsync, ino, a)
	if len(h.chunks) != 1 {
		t.Fatalf("an fsync sent %d chunk writes", len(h.chunks))
	}
	waited := h.sync(fuseproto.OpFlush, ino, c)
	h.held = false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.errno(u, ENOSPC)
	h.errno(waited, ENOSPC)
	h.errno(h.sync(fuseproto.OpFlush, ino, b), ENOSPC)
	h.ok(h.sync(fuseproto.OpFlush, ino, b))
	h.ok(h.sync(fuseproto.OpFlush, ino, c))
	h.ok(h.sync(fuseproto.OpFlush, ino, a))
	if _, buffered, _ := g.Granted(0); buffered != 0 || h.m.wbBytes != 0 {
		t.Fatalf("a failed flush left %d blocks and %d pool bytes buffered", buffered, h.m.wbBytes)
	}
}

// The mounts' run with their WRITEs buffered keeps its invariants: a flush the chunk client
// refuses for want of pool is sent again, and one a device refuses for space fails its handles'
// next FLUSH or FSYNC as the processes expect of a lost write. While a disk of a seed that draws small
// ones is full, the pool grants nothing, so writes go through and the disk refuses those that add data.
func TestAMountsHistoriesKeepTheirInvariantsWritingBack(t *testing.T) {
	var full fullTally
	run := func(seed uint64) {
		r := newDrawnRun(t, seed, plants{})
		r.writeBack = true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		full.add(r)
	}
	seeds.Run(t, 1, 20, run)
	full.meet(t, 21, 4500, 5, 0, run)
}

// The write-back run's found seeds, kept as regression runs.
func TestAMountsHistoriesKeepTheirInvariantsWritingBackOnTheirFoundSeeds(t *testing.T) {
	runFound(t, []uint64{98, 1184, 13027}, func(seed uint64) *fsRun {
		r := newFSRun(t, seed, plants{})
		r.writeBack = true
		return r
	})
}

// Planted, a refused flush's error set on the flushing request's handle alone lets another handle
// of the file close clean, one set on every handle of the mount fails a file no refusal touched,
// one reported at every FLUSH and FSYNC fails a later one under no new
// refusal, and a flush the chunk client refused for want of pool, failed rather than sent again,
// loses acknowledged bytes to a shortage of the node's own memory.
func TestPlantedWriteBackBugsFailTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{lossToOwnOnly: true}, 6, seeds.For(14, 60), invLossReported},
		{plants{lossToAll: true}, 2, seeds.For(41, 60), invErrno},
		{plants{lossKept: true}, 2, seeds.For(44, 60), invErrno},
		{plants{flushDropped: true}, 4, seeds.For(22, 60), invErrno},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newFSRun(t, seed, c.p)
			r.writeBack = true
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}

// A flush the devices took while every handle of its file on the node owes a refusal's loss, but
// lost, fails the mounts' run: the writer's failed fsync reports the refused flush's loss, not
// this one's, so its clean close after covers this write. Seed 2 reads it back as zero.
func TestAFlushLostWhileALossIsOwedFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(20, 60); !seeds.Catch(t, &budget, 2, n, func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{})
		r.writeBack, r.zeroOwed = true, true
		r.inv.Only(invCloseToOpen)
		return breaks(r.run(), invCloseToOpen)
	}) {
		t.Errorf("the scan from seed 2 broke no %q", invCloseToOpen)
	}
}

// An ENOSPC fsync excuses only the writes a refusal before it overlaps: a refusal of the same
// bytes after it returned, here a later writer's flush, says nothing of what it lost, and a read
// between the clean close and that refusal that finds the unrefused write's bytes zero breaks
// close-to-open.
func TestAFailedFsyncIsNotExcusedByARefusalAfterIt(t *testing.T) {
	const file = 2 << 8
	op := func(client uint32, at core.Tick, in, out [sim.OpWords]uint64) sim.Op {
		return sim.Op{Client: client, Invoke: at, Complete: at + 1, Done: true, Input: in, Output: out}
	}
	r := &fsRun{nodeOf: []int{0, 0}}
	r.refusedAt[0] = map[uint64][]core.Tick{2: {9, 30}}
	r.refusedRange[0] = map[uint64][][2]uint64{2: {{16, 32}, {0, 16}}}
	ops := []sim.Op{
		op(0, 0, [4]uint64{sim.FileOpen, 2}, [4]uint64{0, 2}),
		op(0, 2, [4]uint64{sim.FileWrite | file, 0, 16, 7 << 32}, [4]uint64{0, 16}),
		op(0, 4, [4]uint64{sim.FileWrite | file, 16, 16, 7<<32 | 2}, [4]uint64{0, 16}),
		op(0, 10, [4]uint64{sim.FileFsync | file}, [4]uint64{uint64(ENOSPC)}),
		op(0, 12, [4]uint64{sim.FileClose | file}, [4]uint64{}),
		op(1, 14, [4]uint64{sim.FileOpen, 0}, [4]uint64{0, 2}),
		op(1, 16, [4]uint64{sim.FileRead | file, 0, 32}, [4]uint64{0, 32, 7, 0}),
	}
	if _, broken := sim.CloseToOpen(ops, r.lostTo); !broken {
		t.Error("a write no refusal before the failed fsync overlaps was excused, its bytes read back zero")
	}
}

// A write that never reaches the buffer, here one across a chunk boundary, still counts in the
// next heartbeat's ask, as one buffered does.
func TestAWriteThroughCountsInTheAsk(t *testing.T) {
	g := granted(0, 64)
	h := newMount(t, Config{Grants: g, WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, core.ChunkSize-100, make([]byte, 200)))
	b := meta.SessionBeat{Request: 2}
	g.Beat(&b)
	if len(b.Pools) != 1 || b.Pools[0].Ask != 2 {
		t.Fatalf("a write through two blocks asked %+v, want 2 blocks", b.Pools)
	}
}

// oneEntry is the least a kept area does: it holds each entry where the file's last was.
type oneEntry struct {
	core.BufPool
	e Entry
}

func (k *oneEntry) Set(e *Entry) bool {
	e.Index = 1
	k.e = *e
	return true
}
func (k *oneEntry) Clear(e *Entry)    { e.Index = 0 }
func (k *oneEntry) WriteState() error { return nil }
func (k *oneEntry) NewGeneration()    {}

// A buffered write allocates nothing, with its entry set too, which each write here changes.
func BenchmarkABufferedWrite(b *testing.B) {
	for _, kept := range []bool{false, true} {
		b.Run(map[bool]string{false: "private", true: "kept"}[kept], func(b *testing.B) {
			cfg := Config{Grants: granted(0, meta.WritebackBuffer), WriteBack: 8 << 20}
			if kept {
				cfg.Kept = &oneEntry{BufPool: sim.NewPool(16<<20, 0)}
			}
			h := newMount(b, cfg)
			ino, fh := h.create(meta.RootInode, "f")
			r := fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: core.BlockSize, Data: make([]byte, core.BlockSize)}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				r.Unique, r.Offset = uint64(2*i+1<<20), uint64(i%16)*core.BlockSize
				h.m.nodes[ino].shift++
				h.out.Reset()
				h.m.Request(&h.ctx, h.now, &r, &h.out)
				if len(h.out.Chunks) != 0 {
					b.Fatal("a buffered write sent a chunk write")
				}
			}
		})
	}
}

// lossReported checks pr's last call, an fsync, a close or a write that syncs, in a run writing back: one invoked after a
// refused flush of its file, which loses acknowledged writes, that returned without reporting a
// loss since breaks invLossReported. The close of a handle opened read-only waits for no flush, so it
// owes the report only of a refusal its daemon had the answer of, and one after a write that may have hidden the report
// (dropsError) owes none. A call that failed settles the refusals of before its return, once, though a process takes it
// again while it idles, when a later refusal may have come.
func (r *fsRun) lossReported(pr *runProc) {
	if pr.op >= len(r.hist.Ops()) {
		return
	}
	op := r.hist.Ops()[pr.op]
	kind := op.Input[0] & 0xff
	if op.Client != pr.client || kind != sim.FileFsync && kind != sim.FileClose && !sim.Syncs(op) {
		return
	}
	if pr.p.Errno == 0 {
		owed := pr.owed
		if kind == sim.FileClose && pr.reader {
			owed = pr.told
		}
		if kind == sim.FileClose && pr.shortAt >= owed {
			return
		}
		if owed != 0 && op.Invoke >= owed && r.lossErr == nil {
			r.lossErr = r.inodeErrorf(pr.ino, "client %d's %s returned though a flush of its file was refused at %d", pr.client, appendOp(nil, pr.op, op), owed)
		}
		return
	}
	if pr.p.Errno != int32(EIO) && pr.p.Errno != int32(ENOSPC) {
		return
	}
	if pr.reportedBy == pr.op+1 {
		return
	}
	pr.reportedBy = pr.op + 1
	if pr.toldNothing(op) {
		return
	}
	if pr.owed <= op.Complete {
		pr.owed = 0
	}
	if kind != sim.FileWrite {
		pr.reported = op.Complete
	}
}

// refuseOdds is the odds against a device refusing a flush for space in a run writing back.
const refuseOdds = 20

// truncRefuseOdds is refuseOdds in the truncate run, and in one with small disks, which buffers less, as no write is
// granted while they are full.
const truncRefuseOdds = 10

// refuse answers ev, if a flush from a daemon whose node injects faults, with no space one time in
// refuseOdds, as a replica past its write_limit would, and every resend of that flush the same,
// even once the node no longer injects: the flush's acknowledged bytes are lost. A refusal whose
// answer the network drops while a resend lands would lose nothing.
func (r *fsRun) refuse(ctx *core.Context, ev *core.Event) (core.Action, bool) {
	k := daemonOf(ev.Peer.Node)
	if !r.writeBack || ev.Kind != core.EvNetRecv || k < 0 {
		return core.Action{}, false
	}
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	var u chunkstore.Update
	if kind, err := chunkstore.Peek(frame); err != nil || kind != chunkstore.KindWrite || chunkstore.DecodeUpdate(frame, data, &u) != nil || !u.Granted {
		return core.Action{}, false
	}
	if r.refusing[k] == nil {
		r.refusing[k] = map[core.RequestID]bool{}
	}
	refused, seen := r.refusing[k][u.ID]
	if r.injects(ev.Peer.Node) {
		odds := uint64(refuseOdds)
		if r.truncating || r.fillRng != nil {
			odds = truncRefuseOdds
		}
		if chance := r.rng.Chance(1, odds); !seen {
			refused = chance
			r.refusing[k][u.ID] = refused
		}
	}
	if !refused {
		ino := uint64(u.Chunk.Inode)
		owes := func(q *runProc) bool { return q.ino == ino && q.owed != 0 }
		owesNothing := func(q *runProc) bool { return q.ino == ino && q.owed == 0 }
		if r.zeroOwed && ev.Msg.Buf != core.NoBuf && slices.ContainsFunc(r.ds[k].procs, owes) && !slices.ContainsFunc(r.ds[k].procs, owesNothing) {
			clear(ctx.Pool.Bytes(ev.Msg.Buf))
		}
		return core.Action{}, false
	}
	ino, now := uint64(u.Chunk.Inode), r.s.Time()
	counts := !r.kept || r.ds[k].refusedFlush(u.ID, ino)
	if m := r.ds[k].g.m; counts && m != nil && m.nodes[ino] != nil && m.nodes[ino].busy != nil && m.nodes[ino].busy.flush {
		// Not a write of a mount that ended since, which owes the one after it nothing.
		r.lostAgain(k, ino)
	}
	if r.refusedAt[k] == nil {
		r.refusedAt[k] = map[uint64][]core.Tick{}
	}
	if counts {
		r.refusedAt[k][ino] = append(r.refusedAt[k][ino], now)
	}
	if r.refusedRange[k] == nil {
		r.refusedRange[k] = map[uint64][][2]uint64{}
	}
	from := uint64(u.Chunk.Index)*core.ChunkSize + uint64(u.Off)
	if counts {
		r.refusedRange[k][ino] = append(r.refusedRange[k][ino], [2]uint64{from, from + uint64(u.Len)})
	}
	for _, q := range r.ds[k].procs {
		if counts && q.ino == ino && q.owed == 0 {
			q.owed = now
		}
	}
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Status: chunkstore.StatusNoSpace}
	if err := chunkstore.Attach(ctx.Pool, &a.Msg, chunkstore.AppendResponse(nil, &rp), core.NoBuf); err != nil {
		panic(err)
	}
	return a, true
}

// An FDATASYNC sends the file's buffered writes, and once they landed commits the size they extend
// and the mtime, one that leaves the size too: a close after it has nothing left to commit.
func TestAnFdatasyncCommitsTheMtimeOnceItsWritesLanded(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 2), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("hello")))
	h.ok(h.datasync(ino, fh))
	a := h.attr(ino)
	if a.Size != 5 {
		t.Fatalf("an extending fdatasync committed size %d, want 5", a.Size)
	}
	h.now = a.Mtime + 1e9
	h.ok(h.write(ino, fh, 0, []byte("H")))
	h.held = true
	wrote, n := h.now, len(h.txns)
	u := h.datasync(ino, fh)
	if len(h.txns) != n {
		t.Fatal("an fdatasync sent its commit before its writes landed")
	}
	h.chunksLand()
	h.settle()
	h.ok(u)
	if b := h.attr(ino); string(h.data[ino]) != "Hello" || b.Mtime != wrote {
		t.Fatalf("an fdatasync inside the size left %q on the chunks and mtime %d, want the write's %d", h.data[ino], b.Mtime, wrote)
	}
	h.held = false
	n = len(h.txns)
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	if len(h.txns) != n {
		t.Fatal("the close after it committed again")
	}
}

// A READ waits for the WRITEs of its bytes the kernel sent before it: the kernel unlocks a
// written-through page before its WRITE is answered, and an attribute answer with a new mtime can
// drop the page then, so a READ answered from the chunks before the WRITE landed would cache the
// old bytes over the acknowledged write (issue #126). readPastWrite sends it at once.
func TestAReadWaitsForTheWritesOfItsBytesSentBeforeIt(t *testing.T) {
	for _, planted := range []bool{true, false} {
		h := newMount(t, Config{})
		h.m.plant.readPastWrite = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("old old")))
		h.held = true
		w := h.write(ino, fh, 0, []byte("new"))
		other := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 4, Size: 3})
		r := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Offset: 0, Size: 7})
		if want := map[bool]int{true: 3, false: 2}[planted]; len(h.chunks) != want || h.chunks[0].Read || !h.chunks[1].Read {
			t.Fatalf("planted %v: with a WRITE of [0, 3) out, the READs of [4, 7) and [0, 7) sent %+v, want %d calls", planted, h.chunks, want)
		}
		if planted {
			continue
		}
		if d := string(h.m.Dump(nil)); !strings.Contains(d, " behind 1\n") {
			t.Fatalf("the dump does not show the READ held behind the WRITE:\n%s", d)
		}
		h.held = false
		h.answerChunk(h.chunks[1])
		h.serve()
		if got := h.ok(other); string(got) != "old" {
			t.Fatalf("the READ of other bytes gave %q", got)
		}
		h.answerChunk(h.chunks[0])
		h.serve()
		h.ok(w)
		if got := h.ok(r); string(got) != "new old" {
			t.Fatalf("the READ sent after the WRITE gave %q", got)
		}
	}
}

// A read whose chunk its primary answers unfound fails EIO, as an unfound read completes
// (docs/design/chunkstore.md), rather than reading as zeros: the chunk holds acknowledged bytes no
// member can serve.
func TestAnUnfoundChunkReadFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("acknowledged")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 12})
	h.held = false
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("the read sent %+v", h.chunks)
	}
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusUnfound, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.errno(u, EIO)
}

// A copy whose source chunk its primary answers unfound fails EIO and writes nothing, rather than
// copy zeros over the destination as acknowledged bytes.
func TestACopyOfAnUnfoundChunkFailsEIOAndWritesNothing(t *testing.T) {
	h := newMount(t, Config{})
	src, sfh := h.create(meta.RootInode, "src")
	h.ok(h.write(src, sfh, 0, pattern(8000)))
	dst, dfh := h.create(meta.RootInode, "dst")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: src, Fh: sfh, OutNodeID: dst, OutFh: dfh, Length: 8000})
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Fatalf("want the source read alone in flight, got %+v", h.chunks)
	}
	rd := h.chunks[0]
	h.chunks = nil
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: rd.Token, Status: chunkstore.StatusUnfound, Buf: core.NoBuf}, &h.out)
	h.serve()
	for _, c := range h.chunks {
		if !c.Read {
			t.Fatalf("a copy of an unfound chunk wrote the destination at %d", c.Off)
		}
	}
	h.held = false
	h.serve()
	h.errno(u, EIO)
}
