package fsclient

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// statfs sends a STATFS and returns its total, free and available blocks.
func (h *mount) statfs() (blocks, free, avail uint64) {
	h.t.Helper()
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode}))
	if len(b) < 24 {
		h.t.Fatalf("a statfs reply of %d bytes", len(b))
	}
	return binary.LittleEndian.Uint64(b), binary.LittleEndian.Uint64(b[8:]), binary.LittleEndian.Uint64(b[16:])
}

// statfs reports the volume's size as total, the slots' byte counters and the node's own writes
// past its files' committed sizes as used, and as available the smaller of the rest and the
// pool's available figure, from a sum read at most StatfsCache ago.
func TestStatfsReportsTheSizeTheCountersAndThePoolsFigure(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(f, fh, 0, make([]byte, 10000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh}))
	d := h.mkdir(meta.RootInode, "d")
	g, gh := h.create(d, "g")
	h.ok(h.write(g, gh, 0, make([]byte, 5000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: g, Fh: gh}))
	rest := uint64(size-15000) / core.BlockSize
	if b, fr, av := h.statfs(); b != size/core.BlockSize || fr != rest || av != rest {
		t.Fatalf("no pool figure: %d blocks, %d free, %d available; want %d, %d, %d", b, fr, av, size/core.BlockSize, rest, rest)
	}
	h.m.SetPool(100)
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20, Size: size}), Output{}, nil
	other.m.left = meta.SessionLease
	theirs, th := other.create(meta.RootInode, "theirs")
	other.ok(other.write(theirs, th, 0, make([]byte, 8192)))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: theirs, Fh: th}))
	if _, fr, av := h.statfs(); fr != rest || av != 100 {
		t.Fatalf("within the cache: %d free, %d available; want %d, 100", fr, av, rest)
	}
	h.ok(h.write(f, fh, 10000, make([]byte, 4096)))
	if _, fr, _ := h.statfs(); fr != uint64(size-15000-4096)/core.BlockSize {
		t.Fatalf("within the cache, past an uncommitted write of its own: %d free", fr)
	}
	h.ctx.Now += StatfsCache
	if _, fr, _ := h.statfs(); fr != uint64(size-15000-4096-8192)/core.BlockSize {
		t.Fatalf("past the cache: %d free", fr)
	}
}

// A volume filled from two nodes, each appending to its own file and committing, refuses writes
// past its size with ENOSPC, overshooting it by at most one cache period's writes.
func TestAVolumeFilledFromTwoNodesOvershootsByAtMostOneCachePeriod(t *testing.T) {
	const size, chunk, round = 4 << 20, 64 << 10, core.Tick(1_000_000)
	h := newMount(t, Config{Size: size})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20, Size: size}), Output{}, nil
	other.m.left = meta.SessionLease
	type writer struct {
		h       *mount
		ino, fh uint64
		end     uint64
		full    bool
	}
	ws := []*writer{{h: h}, {h: &other}}
	for i, w := range ws {
		w.ino, w.fh = w.h.create(meta.RootInode, string(rune('a'+i)))
	}
	now := core.Tick(1)
	for !ws[0].full || !ws[1].full {
		now += round
		for _, w := range ws {
			if w.full {
				continue
			}
			w.h.ctx.Now = now
			if errno, _ := w.h.reply(w.h.write(w.ino, w.fh, w.end, make([]byte, chunk))); errno == int32(ENOSPC) {
				w.full = true
				continue
			} else if errno != 0 {
				t.Fatalf("a write failed with errno %d", errno)
			}
			w.end += chunk
			w.h.ok(w.h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: w.ino, Fh: w.fh}))
		}
		if now > 1000*round {
			t.Fatal("no ENOSPC")
		}
	}
	total, period := ws[0].end+ws[1].end, uint64(StatfsCache/round)*2*chunk
	if total < size-2*chunk || total > size+period {
		t.Fatalf("the files hold %d bytes of a %d-byte volume; one cache period's writes are %d", total, size, period)
	}
}

// What one node writes with O_DIRECT and does not fsync counts against the volume's size on another, but for
// what its last two raises of the allocation added.
func TestAnotherNodesDirectGrowthCountsInTheVolumesSize(t *testing.T) {
	const chunks = 80
	a := newMount(t, Config{Size: chunks * core.ChunkSize})
	a.ctx.Now = 1
	b := otherNode(a)
	b.m.cfg.Size = a.m.cfg.Size
	total := 0
	for i, h := range []*mount{a, b} {
		ino, fh := h.create(meta.RootInode, string(rune('a'+i)))
		for c := range uint64(chunks * 3 / 4) {
			h.ctx.Now += StatfsCache
			if errno, _ := h.reply(h.send(directAt(ino, fh, (c+1)*core.ChunkSize-pieceLen))); errno == int32(ENOSPC) && h == b {
				break
			} else if errno != 0 {
				t.Fatalf("a write failed with errno %d", errno)
			}
			total++
		}
	}
	if total > chunks+2*maxRaise {
		t.Errorf("the volume of %d chunks took %d", chunks, total)
	}
}

// A node's own writes since its last sum count against the volume's size while the next sum is in
// flight: the write that starts a sum past the cache is refused when the node already filled the
// volume, so the node never overshoots its own writes.
func TestAWriteStartingASumCountsTheNodesWritesSinceTheLast(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(f, fh, 0, make([]byte, size-4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh}))
	h.ctx.Now += StatfsCache
	if errno, _ := h.reply(h.write(f, fh, size-4096, make([]byte, 64<<10))); errno != int32(ENOSPC) {
		t.Fatalf("a write past the size of a volume the node filled answered errno %d, want ENOSPC", errno)
	}
}

// A node's first extending write to a volume another node filled waits for the node's first sum,
// as statfs does, and is refused: before any sum the node knows nothing of the volume's usage.
func TestAFirstWriteToAVolumeAnotherNodeFilledIsRefused(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20, Size: size}), Output{}, nil
	other.m.left = meta.SessionLease
	theirs, th := other.create(meta.RootInode, "theirs")
	other.ok(other.write(theirs, th, 0, make([]byte, size)))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: theirs, Fh: th}))
	f, fh := h.create(meta.RootInode, "f")
	if errno, _ := h.reply(h.write(f, fh, 0, make([]byte, 64<<10))); errno != int32(ENOSPC) {
		t.Fatalf("a first write to a full volume answered errno %d, want ENOSPC", errno)
	}
}

// The first append after a lock's grant starts a sum as any growing WRITE does: it may be the
// mount's first write, and one on a volume that was full goes through once a file was cut and the
// figures aged.
func TestAnAppendUnderALockStartsASum(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	appends := func(name string, n uint32) int32 {
		ino, fh := h.create(meta.RootInode, name)
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		errno, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: n, Data: make([]byte, n), Flags: openAppend}))
		return errno
	}
	if errno := appends("log", 4096); errno != 0 {
		t.Errorf("the mount's first growing write failed with errno %d", errno)
	}
	big, bh := h.create(meta.RootInode, "big")
	h.ok(h.write(big, bh, 0, make([]byte, size-4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: big, Fh: bh}))
	h.ctx.Now += StatfsCache
	h.statfs()
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: big, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize}}))
	h.ctx.Now += StatfsCache
	if errno := appends("log2", 8192); errno != 0 {
		t.Errorf("an append after the big file was cut failed with errno %d", errno)
	}
}

// A SETATTR raising a file's size counts against the volume's size as a WRITE does: one past the
// size is refused with ENOSPC, and the rest stays for writes. One past the largest file a WRITE
// reaches is EFBIG, whatever room is left.
func TestATruncateRaisingTheSizePastTheVolumesIsRefused(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	raise := func(to uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: f, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: to}})
	}
	h.errno(raise(core.ChunkSize<<32+1), EFBIG)
	h.errno(raise(size+1), ENOSPC)
	h.ok(raise(size - 8192))
	if errno, _ := h.reply(h.write(f, fh, size-8192, make([]byte, 16384))); errno != int32(ENOSPC) {
		t.Fatalf("a write past the raised size answered errno %d, want ENOSPC", errno)
	}
	h.ok(h.write(f, fh, size-8192, make([]byte, 8192)))
}

// An extending write waits for the node's first sum, and fails EIO when that sum fails: with no
// sum the node knows nothing of the volume's usage.
func TestAFirstWriteWhoseSumFailsAnswersEIO(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 20})
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.held = true
	n := len(h.replies)
	u := h.write(f, fh, 0, make([]byte, 4096))
	if len(h.reads) != 2 || len(h.replies) != n {
		t.Fatalf("the write sent %d Reads and has %d replies, want its sum's two and none", len(h.reads), len(h.replies)-n)
	}
	h.held = false
	h.m.ReadFailed(&h.ctx, h.reads[0].Token, &h.out)
	h.answerRead(h.reads[1])
	h.serve()
	h.errno(u, EIO)
}

// A sum is two reads, the shard's sum and the volume's record, whatever the slots handed out: one
// per slot made every writing mount's sums grow with the directories ever made, until in the soak
// (#106) they took most of each mount's metadata reads and its requests slowed twentyfold.
func TestASumIsTwoReadsWhateverTheSlotsHandedOut(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 30})
	h.ctx.Now = 1
	for range 100 {
		var f meta.FS
		f.Volume = vol
		if err := f.ReserveSlots(0); err != nil {
			t.Fatal(err)
		}
		h.apply(&f.Txn)
	}
	h.held = true
	n := len(h.replies)
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	reads := 0
	for len(h.reads) > 0 {
		rs := h.reads
		h.reads = nil
		reads += len(rs)
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
	}
	if reads != 2 || len(h.replies) != n+1 {
		t.Fatalf("a statfs on a volume of 1,601 slots handed out sent %d Reads and got %d replies, want 2 and 1", reads, len(h.replies)-n)
	}
}

// Oldest names the request in hand the longest and when the machine took it, for the operator's
// views, and nothing once every request is answered.
func TestOldestNamesTheRequestInHandTheLongest(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 30})
	h.ctx.Now = 5
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	if op, since := h.m.Oldest(); op != "STATFS" || since != 5 {
		t.Fatalf("a held statfs: oldest %q since %d, want STATFS since 5", op, since)
	}
	h.held = false
	for _, rd := range h.reads {
		h.answerRead(rd)
	}
	h.serve()
	if op, _ := h.m.Oldest(); op != "" {
		t.Fatalf("every request answered, oldest %q", op)
	}
}

// A volume made before the shard kept its sum has none, and its first shrink takes the sum below
// zero: statfs and the size check count that as no usage, never as a wrapped figure past the size.
func TestAShardSumBelowZeroCountsAsNoUsage(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(f, fh, 0, make([]byte, 10000)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh}))
	sum, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Tag: meta.SlotSum})
	if err != nil {
		t.Fatal(err)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(sum)}})
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: f, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 0}}))
	h.ctx.Now += StatfsCache
	if _, fr, _ := h.statfs(); fr != size/core.BlockSize {
		t.Fatalf("a sum of -10000: %d blocks free, want %d", fr, size/core.BlockSize)
	}
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(g, gh, 0, make([]byte, 64<<10)))
}

// A mount reads its volume's record again with each sum: after a claim grows, the size check and
// statfs take the new size at the mount's next sum, at most StatfsCache after the resize, with no
// mount again; a statfs answers once its usage sum does, so the one that starts the sum may show
// the old size and the next the new. A failed read of the record leaves the size as it was, and a
// record smaller than the size the mount took changes nothing.
func TestAMountTakesItsVolumesNewSize(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	record, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		t.Fatal(err)
	}
	resize := func(n uint64) {
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(record, meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: n}))}})
	}
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(f, fh, 0, make([]byte, size-4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh}))
	resize(2 * size)
	if b, _, _ := h.statfs(); b != size/core.BlockSize {
		t.Fatalf("within the cache of the last sum: %d blocks, want %d", b, size/core.BlockSize)
	}
	if errno, _ := h.reply(h.write(f, fh, size-4096, make([]byte, 64<<10))); errno != int32(ENOSPC) {
		t.Fatalf("a write past the old size within the cache answered errno %d, want ENOSPC", errno)
	}
	h.ctx.Now += StatfsCache
	h.ok(h.write(f, fh, size-4096, make([]byte, 64<<10)))
	if b, fr, _ := h.statfs(); b != 2*size/core.BlockSize || fr != (size+4096-64<<10)/core.BlockSize {
		t.Fatalf("past the cache: %d blocks, %d free; want %d, %d", b, fr, 2*size/core.BlockSize, (size+4096-64<<10)/core.BlockSize)
	}
	resize(3 * size)
	h.ctx.Now += StatfsCache
	h.held, h.reads = true, nil
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	h.held = false
	h.m.ReadFailed(&h.ctx, h.reads[1].Token, &h.out)
	h.answerRead(h.reads[0])
	h.serve()
	if b := binary.LittleEndian.Uint64(h.ok(u)); b != 2*size/core.BlockSize {
		t.Fatalf("a failed read of the record: %d blocks, want %d", b, 2*size/core.BlockSize)
	}
	h.ctx.Now += StatfsCache
	h.statfs()
	if b, _, _ := h.statfs(); b != 3*size/core.BlockSize {
		t.Fatalf("the sum after a failed read of the record: %d blocks, want %d", b, 3*size/core.BlockSize)
	}
	resize(size / 2)
	h.ctx.Now += StatfsCache
	h.statfs()
	if b, _, _ := h.statfs(); b != 3*size/core.BlockSize {
		t.Fatalf("a smaller record: %d blocks, want %d", b, 3*size/core.BlockSize)
	}
}

// A write past the cache that starts the mount's sum after a claim grew is checked against the size
// that sum reads, not refused on the size it replaces: a pod near full whose claim grew gets its next
// extending write through, as a statfs first would have let it.
func TestAWritePastTheCacheTakesTheNewSizeOfTheSumItStarts(t *testing.T) {
	const size = 1 << 20
	h := newMount(t, Config{Size: size})
	record, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		t.Fatal(err)
	}
	h.ctx.Now = 1
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(f, fh, 0, make([]byte, size-4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: f, Fh: fh}))
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(record, meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: 2 * size}))}})
	h.ctx.Now += StatfsCache
	if errno, _ := h.reply(h.write(f, fh, size-4096, make([]byte, 64<<10))); errno != 0 {
		t.Fatalf("the write that started the sum reading the grown record answered errno %d, want 0", errno)
	}
}

// The record's read must not hold a statfs whose usage sum answered: the record may sit in another
// Raft group than the volume's sum key, and before the record was read with each sum a statfs
// waited on the sum key's group alone.
func TestAStatfsAnswersOnceItsUsageSumDoesWhateverTheRecordRead(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 20})
	h.ctx.Now = 1
	h.statfs()
	h.ctx.Now += StatfsCache
	h.held, h.reads = true, nil
	n := len(h.replies)
	h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	h.held = false
	h.answerRead(h.reads[0])
	h.serve()
	if len(h.replies) != n+1 {
		t.Fatalf("a statfs whose usage sum answered and whose record read did not got %d replies, want 1", len(h.replies)-n)
	}
}
