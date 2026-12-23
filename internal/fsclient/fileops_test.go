package fsclient

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func (h *mount) fallocate(ino, fh, off, n uint64, mode uint32) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: ino, Fh: fh, Offset: off, Length: n, OpFlags: mode})
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i%251 + 1)
	}
	return b
}

// An allocation raises the size as a truncate up does, within the volume's size, and under
// KEEP_SIZE changes nothing; a punch zeroes its range, which may pass the largest file, and changes
// the mtime, so another node's open drops its cache. Other modes are not supported.
func TestFallocateFromAnotherNode(t *testing.T) {
	const size = 8 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	ino, fh := h.create(meta.RootInode, "f")
	data := pattern(10000)
	h.ok(h.write(ino, fh, 0, data))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))

	h.ok(h.fallocate(ino, fh, 0, 1<<20, 0))
	if a := h.attr(ino); a.Size != 1<<20 {
		t.Fatalf("size %d after an allocation of 1 MiB", a.Size)
	}
	h.ok(h.fallocate(ino, fh, 0, 4096, 0))
	h.ok(h.fallocate(ino, fh, 0, 2<<20, fuseproto.FallocKeepSize))
	if a := h.attr(ino); a.Size != 1<<20 {
		t.Fatalf("size %d after allocations within it and under KEEP_SIZE, want 1 MiB", a.Size)
	}
	h.errno(h.fallocate(ino, fh, 0, size+1, 0), ENOSPC)
	h.errno(h.fallocate(ino, fh, 0, size+1, fuseproto.FallocKeepSize), ENOSPC)
	for _, mode := range []uint32{fuseproto.FallocPunchHole, 0x08, 0x20, 0x40, fuseproto.FallocZeroRange | fuseproto.FallocPunchHole, fuseproto.FallocZeroRange | 0x20} {
		h.errno(h.fallocate(ino, fh, 0, 4096, mode), EOPNOTSUPP)
	}

	before := h.attr(ino)
	h.now += 1e9
	h.ok(h.fallocate(ino, fh, 100, 200, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
	if a := h.attr(ino); a.Size != 1<<20 || a.Mtime == before.Mtime {
		t.Fatalf("a punch left size %d and mtime %d (was %d), want 1 MiB and a new mtime", a.Size, a.Mtime, before.Mtime)
	}
	want := bytes.Clone(data)
	clear(want[100:300])
	b := otherNode(h)
	bfh := b.open(ino).Fh
	if got := b.read(ino, bfh, 0, 10000); !bytes.Equal(got, want) {
		t.Fatal("another node reads the punched file wrong")
	}
	if got := b.read(ino, bfh, 1<<20-4096, 8192); len(got) != 4096 || !bytes.Equal(got, make([]byte, 4096)) {
		t.Fatalf("another node reads %d bytes at the allocation's end, want 4096 zeros", len(got))
	}
	h.errno(h.fallocate(ino, fh, 0, 1<<62, 0), EFBIG)
	h.ok(h.fallocate(ino, fh, 0, 1<<62, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
}

// SEEK_DATA and SEEK_HOLE find data below the file's alloc_end and a hole past it to its size,
// where both answer ENXIO.
func TestLseekFindsHolesAndData(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 64 << 20}}))
	h.ok(h.write(ino, fh, 4096, []byte("data")))
	end := h.attr(ino).AllocEnd * core.ChunkSize
	if end == 0 || end >= 64<<20 {
		t.Fatalf("alloc_end %d bytes, want a hole past it", end)
	}
	seek := func(off uint64, whence uint32) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, Offset: off, OpFlags: whence})
	}
	for _, c := range []struct {
		off    uint64
		whence uint32
		want   uint64
	}{{0, fuseproto.SeekData, 0}, {4096, fuseproto.SeekData, 4096}, {0, fuseproto.SeekHole, end}, {end, fuseproto.SeekHole, end}, {end + 1, fuseproto.SeekHole, end + 1}} {
		if b := h.ok(seek(c.off, c.whence)); len(b) != 8 || binary.LittleEndian.Uint64(b) != c.want {
			t.Errorf("lseek(%d, %d) answered %x, want %d", c.off, c.whence, b, c.want)
		}
	}
	if _, _, a, _ := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); a.Blocks != end/512 {
		t.Errorf("st_blocks %d, want alloc_end's %d", a.Blocks, end/512)
	}
	h.errno(seek(end, fuseproto.SeekData), ENXIO)
	h.errno(seek(64<<20, fuseproto.SeekHole), ENXIO)
	h.errno(seek(64<<20, fuseproto.SeekData), ENXIO)
}

// A file written at its start and far past it has a hole between, which st_blocks leaves out, as
// Linux and NFS do: generic/308's file, one block at 16 TiB, showed 16 TiB of blocks (#209).
func TestAHoleBelowAllocEndIsNoBlocksToStBlocks(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("a")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 64<<20, []byte("b")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	lo, hi, size := a.HoleLo*core.ChunkSize, a.HoleHi*core.ChunkSize, uint64(64<<20+1)
	if lo == 0 || hi != 64<<20 || a.Size != size {
		t.Fatalf("attributes %+v, want a hole up to chunk 16", a)
	}
	if _, _, fa, _ := fuseproto.DecodeAttrOut(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))); fa.Blocks != (lo+size-hi+511)/512 {
		t.Errorf("st_blocks %d, want %d: the chunks below the hole and the bytes from its end to the size", fa.Blocks, (lo+size-hi+511)/512)
	}
}

// A copy reads the source and writes the destination inside the daemon, at most MaxWrite bytes a
// request, and answers how many it copied: none from the source's end.
func TestCopyFileRangeFromAnotherNode(t *testing.T) {
	h := newMount(t, Config{})
	src, sfh := h.create(meta.RootInode, "src")
	data := pattern(300 << 10)
	for off := 0; off < len(data); off += MaxWrite {
		h.ok(h.write(src, sfh, uint64(off), data[off:min(len(data), off+MaxWrite)]))
	}
	dst, dfh := h.create(meta.RootInode, "dst")
	in, at := uint64(1000), uint64(5000)
	for {
		b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: src, Fh: sfh, Offset: in, OutNodeID: dst, OutFh: dfh, OutOffset: at, Length: 1 << 30}))
		n := uint64(binary.LittleEndian.Uint32(b))
		if n > MaxWrite {
			t.Fatalf("one copy answered %d bytes, more than MaxWrite", n)
		}
		if n == 0 {
			break
		}
		in, at = in+n, at+n
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: dst, Fh: dfh}))
	b := otherNode(h)
	bfh := b.open(dst).Fh
	var got []byte
	for off := uint64(0); ; off += MaxWrite {
		r := b.read(dst, bfh, off, MaxWrite)
		if got = append(got, r...); len(r) < MaxWrite {
			break
		}
	}
	if want := append(make([]byte, 5000), data[1000:]...); !bytes.Equal(got, want) {
		t.Fatalf("another node reads %d bytes of the copy, want %d as copied", len(got), len(want))
	}
}

// A punch zeroes bytes another node committed since this node last read the file's attributes:
// it answers success, so a stale size must not cut its range.
func TestAPunchReachesBytesAnotherNodeCommitted(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	bfh := b.open(ino).Fh
	data := pattern(10000)
	b.ok(b.write(ino, bfh, 0, data))
	b.ok(b.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: bfh}))
	h.ok(h.fallocate(ino, fh, 0, 10000, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
	if got := b.read(ino, bfh, 0, 10000); !bytes.Equal(got, make([]byte, 10000)) {
		t.Fatal("a punch answered success but left bytes another node committed")
	}
}

// A punch sends nothing at or past alloc_end: no chunk there holds data, and a partial punch of a
// tombstoned chunk there writes a zero block that no purge, which stops at alloc_end, frees.
func TestAPunchSendsNothingPastAllocEnd(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(8192)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 3 * core.ChunkSize}}))
	end := h.attr(ino).AllocEnd
	h.held = true
	h.fallocate(ino, fh, core.ChunkSize+4096, 4096, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
	for _, c := range drainHeld(h) {
		if c.Punch != 0 && (c.Off+c.Punch-1)/core.ChunkSize >= end {
			t.Fatalf("a punch sent [%d, +%d) at or past alloc_end %d chunks: a tombstoned chunk there gets a zero block no purge frees", c.Off, c.Punch, end)
		}
	}
}

// A punch whose handle's session the mount left while it waited for its flush fails EIO rather
// than punch under the new session, as a WRITE whose session was left during its raise does.
func TestAPunchWhoseSessionWasLeftDuringItsFlushFails(t *testing.T) {
	g := granted(0, 64)
	h := newMount(t, Config{Grants: g, WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(8000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.held = true
	u := h.fallocate(ino, fh, 0, 4096, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize)
	if len(h.chunks) != 1 || h.chunks[0].Punch != 0 {
		t.Fatalf("want the flush alone in flight, got %+v", h.chunks)
	}
	flush := h.chunks[0]
	h.chunks = nil
	var out Output
	h.m.SetSession(8, &out)
	h.answerChunk(flush)
	h.serve()
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	for _, c := range h.chunks {
		if c.Punch != 0 {
			t.Fatalf("a punch on a handle of the session the mount left was sent under the new one: %+v", c)
		}
	}
	h.held = false
	h.serve()
	h.errno(u, EIO)
}

// A copy whose destination handle's session the mount left while it read the source fails EIO
// rather than write under the new session, as a WRITE whose session was left during its raise does.
func TestACopyWhoseSessionWasLeftDuringItsReadFails(t *testing.T) {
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
	var out Output
	h.m.SetSession(8, &out)
	h.answerChunk(rd)
	h.serve()
	for _, c := range h.chunks {
		if !c.Read && c.Punch == 0 {
			t.Fatalf("a copy to a handle of the session the mount left wrote under the new one: %+v", c.Off)
		}
	}
	h.held = false
	h.serve()
	h.errno(u, EIO)
}

// An allocation raises the size another node lowered since this node last read the file's
// attributes, once the truncate's purge is done, rather than take the stale size for already
// covering its range.
func TestAnAllocationRaisesASizeAnotherNodeLowered(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(10000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}))
	a := h.attr(ino)
	a.Size = 0
	h.setAttr(ino, a)
	purge, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(purge)}})
	h.ok(h.fallocate(ino, fh, 0, 5000, 0))
	if a := h.attr(ino); a.Size != 5000 {
		t.Fatalf("size %d after an allocation of 5000 bytes over a file another node truncated to 0", a.Size)
	}
}

// beside is another node's mount over h's State, under session 7+i.
func (h *mount) beside(i uint64) *mount {
	cfg := h.m.cfg
	cfg.Session += i
	m := New(cfg)
	m.left = meta.SessionLease
	m.node(meta.RootInode).attr = rootAttr
	return &mount{t: h.t, m: m, s: h.s, ctx: core.Context{Pool: sim.NewPool(64<<20, 1<<16)}, now: h.now, data: h.data, vers: h.vers}
}

// Four nodes close a file they wrote inside of, each close's Txn built on the same attributes
// before any lands: each commits with that one Txn, none reading the attributes again, and the
// stored mtime moves past each node's write, ctime staying for an extension to compare (#191, #274).
func TestNodesClosingAFileAtOnceEachCommitWithItsFirstTxn(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.attr(ino)
	nodes, fhs := []*mount{h}, []uint64{fh}
	for i := range uint64(3) {
		o := h.beside(i + 1)
		o.entry(o.lookup(meta.RootInode, "f"))
		nodes, fhs = append(nodes, o), append(fhs, o.open(ino).Fh)
	}
	flushes := make([]uint64, len(nodes))
	for i, o := range nodes {
		o.now = before.Mtime + int64(i)*1000
		o.ok(o.write(ino, fhs[i], uint64(i)*100, []byte("x")))
		o.held = true
		flushes[i] = o.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fhs[i]})
		if len(o.sent) != 1 || len(o.reads) != 0 {
			t.Fatalf("node %d's close sent %d Txns and %d reads, want one Txn", i, len(o.sent), len(o.reads))
		}
	}
	for i, o := range nodes {
		s := o.sent[0]
		o.sent = o.sent[:0]
		o.answerTxn(s)
		o.serve()
		if len(o.sent)+len(o.reads) != 0 {
			t.Fatalf("node %d's close lost its Txn to another's and sent %d Txns and %d reads more", i, len(o.sent), len(o.reads))
		}
		o.ok(flushes[i])
	}
	a := h.attr(ino)
	if want := before.Mtime + 3000; a.Mtime < want || a.Size != before.Size || a.Ctime != before.Ctime {
		t.Fatalf("after the closes size %d mtime %d ctime %d, want size %d, mtime at least %d, ctime %d", a.Size, a.Mtime, a.Ctime, before.Size, want, before.Ctime)
	}
}

// A close that lands after another node's caches the times its Touch stored, so the node's next
// commit, an extension, builds on the stored attributes and lands with its first Txn (#191).
func TestACloseLandingAfterAnothersCachesTheTimesItStored(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	before := h.attr(ino)
	o := h.beside(1)
	o.entry(o.lookup(meta.RootInode, "f"))
	nodes, fhs := []*mount{h, o}, []uint64{fh, o.open(ino).Fh}
	h.now, o.now = before.Mtime+1000, before.Mtime+1
	flushes := make([]uint64, len(nodes))
	for i, n := range nodes {
		n.ok(n.write(ino, fhs[i], 0, []byte("x")))
		n.held = true
		flushes[i] = n.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fhs[i]})
	}
	for i, n := range nodes {
		s := n.sent[0]
		n.sent = n.sent[:0]
		n.answerTxn(s)
		n.serve()
		n.ok(flushes[i])
	}
	o.held = false
	o.ok(o.write(ino, fhs[1], 4096, []byte("y")))
	o.held = true
	f := o.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fhs[1]})
	if len(o.sent) != 1 || len(o.reads) != 0 {
		t.Fatalf("the extending close sent %d Txns and %d reads, want one Txn", len(o.sent), len(o.reads))
	}
	s := o.sent[0]
	o.sent = o.sent[:0]
	o.answerTxn(s)
	o.serve()
	if len(o.sent)+len(o.reads) != 0 {
		t.Fatalf("the extending close lost its compare to the times its node's Touch stored: %d Txns and %d reads more", len(o.sent), len(o.reads))
	}
	o.ok(f)
}

// A close that leaves the size stores an mtime no older than the one stat showed before it.
func TestACloseInsideTheSizeStoresTheMtimeStatShowed(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.changedElsewhere(ino)
	h.rw(ino, fh, 0, 64)
	h.rw(ino, fh, 0, 64)
	shown := h.mtime(ino)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Mtime < shown {
		t.Fatalf("the close stored mtime %d, below the %d stat showed before it", a.Mtime, shown)
	}
}

// A write past the allocation commits its raise while another node commits its writes inside the
// file once every three of the writing node's round trips to the MetaStore:
//   - a process writes 100 bytes to f and fsyncs them, so chunk 0 is allocated;
//   - it writes past the allocation, which takes a raise of alloc_end;
//   - round by round its reads and Txns are answered, and before every third round another node
//     writes inside f and fsyncs, which moves f's mtime and fails a raise built on the times before.
//
// Issue #267: seed 8328386124 of the truncate run kept a write in its raise for over 100 ms while
// another node's fsyncs failed each try, every retry reading the purge entry again after it read
// the attributes, so its raise went two round trips after the attributes it compared.
func TestARaiseCommitsWhileAnotherNodeCommitsItsWritesEveryThirdRound(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	h.held = true
	u := h.write(ino, fh, 3*core.ChunkSize, []byte("past"))
	for round := 0; !h.replied(u); round++ {
		if round == 20 {
			t.Fatalf("the write past the allocation is still unanswered after %d rounds", round)
		}
		rds, ss, cs := h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks = nil, nil, nil
		if round%3 == 0 {
			b.ok(b.write(ino, bfh, 0, []byte("b")))
			b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		}
		for _, rd := range rds {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
	}
}

// A retried raise whose purge read answers before another node's truncate puts a purge entry, and
// whose attribute read answers after it, does not commit while that purge is pending: the two
// reads the retry sends together carry no order, so only the raise Txn's own check keeps it off.
func TestARetriedRaiseDoesNotCommitOverAPurgeItsPairedReadsMissed(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	b := otherNode(h)
	bfh := b.open(ino).Fh
	purgeKey, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	pending := func() bool {
		return len(h.scanNow(Read{Start: purgeKey, End: append(bytes.Clone(purgeKey), 0), Limit: 1})) > 0
	}
	h.held = true
	u := h.write(ino, fh, 3*core.ChunkSize, []byte("past"))
	truncated := false
	for round := 0; round < 20 && !h.replied(u); round++ {
		rds, ss, cs := h.reads, h.sent, h.chunks
		h.reads, h.sent, h.chunks = nil, nil, nil
		var k meta.Key
		if !truncated && len(rds) == 2 && meta.DecodeKey(rds[1].Start, &k) == nil && k.Tag == meta.SlotPurge {
			h.answerRead(rds[1])
			h.truncatedElsewhere(ino)
			truncated = true
			h.answerRead(rds[0])
			rds = nil
		}
		for _, rd := range rds {
			h.answerRead(rd)
		}
		if !truncated && len(ss) > 0 {
			b.ok(b.write(ino, bfh, h.attr(ino).Size, []byte("b")))
			b.ok(b.sync(fuseproto.OpFsync, ino, bfh))
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		for _, c := range cs {
			h.answerChunk(c)
		}
		h.serve()
		if truncated && pending() && h.attr(ino).AllocEnd > 1 {
			t.Fatalf("round %d: the raise committed alloc_end %d while the truncate's purge is pending", round, h.attr(ino).AllocEnd)
		}
	}
	if !truncated {
		t.Fatal("no retried raise sent its attribute and purge reads together")
	}
}
