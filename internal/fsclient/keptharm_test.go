package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A second crash, in what the successor of the first does, loses nothing either: state in, a write kept past the
// size and an fsync; events, a crash at any point of the two, then one at any point of the resent call, its flush and its
// commit; state out, as if no daemon had died.
func TestACrashInASuccessorsFlushLosesNothing(t *testing.T) {
	flushed := 0
	for first, more := 0, true; more; first++ {
		for second := 0; ; second++ {
			f := keptFile(t, 100, first, second)
			f.write(50, 200)
			f.sync(0)
			f.check(fmt.Sprintf("crashes %d and %d", first, second))
			if len(f.c.took) == 2 && f.c.took[0].Holds() && !f.c.took[1].Holds() {
				flushed++
			}
			if left := len(f.c.at); left > 0 {
				more = left == 1
				break
			}
		}
	}
	if flushed == 0 {
		t.Error("no second crash fell between a successor's flush and its commit")
	}
}

// What other nodes do while no daemon runs waits for the successor, as it would for the daemon: state in, a write kept
// past a file's size, under a lock of the file, and a crash; events, another node's truncate, removal of the file or lock request, and only then the
// successor; state out, nothing the truncate cut comes back, the file the node has open reads as written and its
// owner is told of its close only after its bytes are stored, and the next holder of the lock reads them. The entry is gone before the
// successor lets go each time.
func TestAKeptBufferWaitsForNoOtherNodesHarm(t *testing.T) {
	before := func(t *testing.T, log []string, first, then string) {
		t.Helper()
		s := strings.Join(log, ", ")
		if i, j := strings.Index(s, first), strings.Index(s, then); i < 0 || j < 0 || i > j {
			t.Errorf("the successor did %s: want %q before %q", s, first, then)
		}
	}
	setup := func(t *testing.T) (h, other *mount, a *area, ino, fh uint64) {
		h = newMount(t, keptConfig(t))
		a = h.m.cfg.Kept.(*area)
		ino, fh = h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(8192)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 8192, bytes.Repeat([]byte{0xff}, 4096)))
		other = otherNode(h)
		return h, other, a, ino, fh
	}
	t.Run("a truncate", func(t *testing.T) {
		h, other, a, ino, fh := setup(t)
		ofh := other.open(ino).Fh
		st := a.stateNow()
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: ofh, Size: 5000}}))
		ask := h.ask(ino)
		if !ask.Cuts {
			t.Fatal("the truncate left no purge")
		}
		h.takeOver(st, st.session)
		a.log = nil
		h.m.Drain(&h.ctx, ask, &h.out)
		h.serve()
		before(t, a.log, "clear", "drained")
		h.punch(ino, h.m.key(nil, ino, meta.SlotPurge, nil))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		if s := h.attr(ino); s.Size != 5000 || bytes.Contains(h.data[ino], []byte{0xff}) {
			t.Errorf("after the cut to 5000 the file is %d bytes, and the store holds the write it cut: %t", s.Size, bytes.Contains(h.data[ino], []byte{0xff}))
		}
	})
	t.Run("a removal", func(t *testing.T) {
		h, other, a, ino, fh := setup(t)
		st := a.stateNow()
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		h.takeOver(st, st.session)
		if got := h.read(ino, fh, 8192, 4096); !bytes.Equal(got, bytes.Repeat([]byte{0xff}, 4096)) {
			t.Errorf("a read of the removed file gives %d bytes, not the kept write", len(got))
		}
		a.log = nil
		h.release(ino, fh)
		before(t, a.log, "clear", "closed")
		if len(a.entries) != 0 {
			t.Errorf("the closed file's entry stays: %+v", a.entries)
		}
	})
	t.Run("a lock", func(t *testing.T) {
		h, other, a, ino, fh := setup(t)
		ofh := other.open(ino).Fh
		st := a.stateNow()
		try := lk(fuseproto.OpSetlk, ino, ofh, 9, 0, wholeFile, fuseproto.LockWrite, false)
		if errno, _ := other.reply(other.send(try)); errno == 0 {
			t.Fatal("another node took the lock while no daemon ran")
		}
		h.takeOver(st, st.session)
		a.log = nil
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false)))
		before(t, a.log, "flush [8192,12288)", "clear")
		if h.attr(ino).Size != 12288 || !strings.HasSuffix(strings.Join(a.log, ", "), "clear, txn, answer") {
			t.Errorf("the unlock left %d bytes stored, and the successor did %v", h.attr(ino).Size, a.log)
		}
		other.ok(other.send(try))
		if got := other.read(ino, ofh, 8192, 4096); !bytes.Equal(got, bytes.Repeat([]byte{0xff}, 4096)) {
			t.Errorf("the next holder of the lock reads %q...", got[:min(len(got), 8)])
		}
	})
}

// A successor that goes on with a file's writes keeps what its state said of older ones: a handle that was never told of a loss an fsync
// reported through another hears of it, and only that one; the file has no new loss, so the other handle reads on. A file
// past the index's bound lost its writes, which each handle hears of.
func TestAKeptWriteHidesNoOlderLossAndMakesNoNewOne(t *testing.T) {
	h := newMount(t, keptConfig(t))
	ino, a := h.create(meta.RootInode, "f")
	b := h.openAs(ino, rdwr).Fh
	h.ok(h.write(ino, a, 0, pattern(64)))
	h.held = true
	u := h.sync(fuseproto.OpFsync, ino, b)
	h.held = false
	h.flushRefused()
	h.errno(u, ENOSPC)
	h.ok(h.write(ino, b, 0, pattern(64)))
	h.keptSuccessor(true)
	if ls := h.m.Unreported(nil); h.m.unreported.of(ino) != nil || h.m.handles[a].lost == 0 || h.m.handles[b].lost != 0 {
		t.Errorf("the untold handle's loss is %d, the other's %d, and the state's losses %+v", h.m.handles[a].lost, h.m.handles[b].lost, ls)
	}
	if got := h.data[ino]; bytes.Equal(got, pattern(64)) {
		t.Fatal("the kept write is stored already")
	}
	h.errno(h.sync(fuseproto.OpFsync, ino, a), EIO)
	h.ok(h.sync(fuseproto.OpFsync, ino, a))
	h.ok(h.sync(fuseproto.OpFsync, ino, b))
	if got := h.read(ino, b, 0, 64); !bytes.Equal(got, pattern(64)) {
		t.Errorf("the kept write reads %q", got)
	}

	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h = newMount(t, cfg)
	f, fh := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.ok(h.write(g, gh, 0, pattern(100)))
	h.keptSuccessor(true)
	h.errno(h.sync(fuseproto.OpFsync, g, gh), EIO)
	h.ok(h.sync(fuseproto.OpFsync, f, fh))
	if a := h.attr(f); a.Size != 100 {
		t.Errorf("the kept file is %d bytes", a.Size)
	}
}

// A write kept since the state that says each handle is to hear of all that can be lost is one more to lose, which a successor
// says of its own: state in, that state, and the file's next write in its entry; state out, one that says no such thing.
func TestAKeptWriteSinceTheStateIsOneNobodyHeardTheLossOf(t *testing.T) {
	cfg := keptConfig(t)
	cfg.Kept = newArea(t, 16<<20, 1)
	h := newMount(t, cfg)
	g, gh := h.create(meta.RootInode, "g")
	f, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(g, gh, 0, pattern(100)))
	h.ok(h.write(f, fh, 0, pattern(100)))
	h.keptSuccessor(true)
	h.ok(h.sync(fuseproto.OpFsync, g, gh))
	st := cfg.Kept.(*area).stateNow()
	if !slices.Contains(st.unreported, Unreported{f, Heard}) {
		t.Fatalf("the state's losses are %+v", st.unreported)
	}
	h.ok(h.write(f, fh, 0, pattern(64)))
	h.takeOver(st, st.session)
	if ls := h.m.Unreported(nil); slices.Contains(ls, Unreported{f, Heard}) {
		t.Errorf("the successor's losses are %+v", ls)
	}
}

// What a kept write grows its file by, not the whole file, counts in the volume's usage before the write is committed:
// state in, a file of 60 KiB with 4 KiB more kept, in a volume of 100 KiB; state out, room for 36 KiB and no byte more.
func TestAKeptWriteCountsItsGrowthInTheVolumesUsage(t *testing.T) {
	const kib = 1 << 10
	for _, n := range []int{36 * kib, 36*kib + 1} {
		cfg := keptConfig(t)
		cfg.Size = 100 * kib
		h := newMount(t, cfg)
		h.ctx.Now = 1
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, pattern(60*kib)))
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 60*kib, pattern(4*kib)))
		g, gh := h.create(meta.RootInode, "g")
		h.ctx.Now += StatfsCache
		h.keptSuccessor(true)
		if _, free, _ := h.statfs(); free != 36*kib/core.BlockSize {
			t.Errorf("%d blocks are free, want 9", free)
		}
		want := int32(0)
		if n > 36*kib {
			want = int32(ENOSPC)
		}
		if errno, _ := h.reply(h.write(g, gh, 0, pattern(n))); errno != want {
			t.Errorf("a write of %d bytes to another file answered %d, want %d", n, errno, want)
		}
	}
}

// The volume's usage waits for the sizes of the files with kept writes alone, not for one a write asked for: state in, a file open
// across a restart, and the read of its size out for a write; event, a statfs; state out, the statfs answered while that
// read still is.
func TestTheVolumesUsageWaitsForNoSizeItDoesNotCount(t *testing.T) {
	h := newMount(t, Config{Size: 1 << 20})
	h.ctx.Now = 1
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.statfs()
	h.held = true
	w := h.write(ino, fh, 0, pattern(200))
	size := h.take()
	h.ctx.Now += StatfsCache
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpStatfs, NodeID: meta.RootInode})
	for n := 0; n < 50 && len(h.reads) > 0; n++ {
		h.answerNext()
	}
	if len(size) == 0 || h.answered(w) || !h.answered(u) {
		t.Fatalf("%d reads are out for the write, answered %t; the statfs is answered: %t", len(size), h.answered(w), h.answered(u))
	}
	h.reads = append(h.reads, size...)
	h.finish()
	h.ok(w)
}

// A release from before the kept buffers says of a loss nobody was told of that the handle is Lost, and nothing else. State in, such a handle; events, a
// daemon takes it over and names a generation in a state before its first session, and another takes over from
// that; state out, the handle still fails its next fsync.
func TestALossOfAnOlderStateOutlivesTwoSuccessors(t *testing.T) {
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: newArea(t, 16<<20, 16)}, 1)
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 1, Ino: 5, Lost: true}}, nil, 0)
	hs := g.Handles(nil)
	a := newArea(t, 16<<20, 16)
	g = NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	g.Resume(7, 11, fuseproto.Params{}, hs, nil, 0)
	g.ResumeKept(1, nil)
	g.SetGrants(&meta.GrantClient{}, 1<<20)
	g.SetSession(ctx, 7, meta.SessionLease, &MountOutput{})
	if g.m.handles[1].lost == 0 {
		t.Error("the handle's loss is dropped in silence")
	}
}

// A mount handed kept entries counts their blocks as buffered at once, sends nothing of them before the storage nodes refuse
// its predecessor's messages, and then flushes them to the volume's pool its state names, though the volume's record was
// not read yet: state in, an open file with 5000 bytes kept; events, the session, an owner's ask to drain the file,
// Settled, and the ask again; state out, one flush of those bytes, after the second ask. Planted noIncFence, one goes before:
// the dead daemon's own flush of them, still on its way, could land over whatever the node writes after it.
func TestAMountFlushesKeptBytesOnlyOnceItsPredecessorIsFenced(t *testing.T) {
	for _, planted := range []bool{false, true} {
		if before, after := keptFlushes(t, plants{noIncFence: planted}); planted != (before > 0) || before+after != 1 {
			t.Errorf("planted %t: %d flushes went before the predecessor was fenced and %d after, want 1 in all", planted, before, after)
		}
	}
}

// keptFlushes counts what the script above flushes before and after Settled.
func keptFlushes(t *testing.T, p plants) (before, after int) {
	t.Helper()
	ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	a := newArea(t, 16<<20, 16)
	g := NewMount(Config{Volume: vol, Mount: 1, SlotLimit: 1 << 20, Kept: a}, 1)
	a.machine = func() *Machine { return g.m }
	buf, err := a.Alloc(8192)
	if err != nil {
		t.Fatal(err)
	}
	copy(a.Bytes(buf), pattern(5000))
	e := Entry{Index: 1, Ino: 5, End: 5000, Ctime: 1, Spans: [KeptSpans]Span{{Buf: buf, Size: 8192, Hi: 5000}}}
	g.plant = p
	g.Resume(7, 9, fuseproto.Params{}, []Handle{{Fh: 1, Ino: 5, Lost: true}}, nil, 0)
	g.ResumeKept(1, []Entry{e})
	grants := &meta.GrantClient{}
	for range 2 {
		g.SetGrants(grants, 1<<20)
	}
	if _, n, _ := grants.Granted(1); n != 2 {
		t.Fatalf("%d blocks count as buffered, want 2", n)
	}
	out := &MountOutput{}
	flushes := func() (n int) {
		var u chunkstore.Update
		for i := range out.Actions {
			if x := &out.Actions[i]; x.Kind == core.ActNetSend && !x.Msg.Group() {
				frame, data := chunkstore.Frame(ctx.Pool, &x.Msg)
				if k, err := chunkstore.Peek(frame); err == nil && k == chunkstore.KindWrite && chunkstore.DecodeUpdate(frame, data, &u) == nil && u.Chunk.Inode == 5 {
					n++
				}
			}
		}
		out.Reset()
		return n
	}
	tbl := runTable()
	g.SetMembership(ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, out)
	g.SetTable(ctx, &tbl, nil, out)
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 9, Live: []uint64{7}, Incs: []uint64{9}})
	g.mapped = true // the shard map is not what this test is about
	drain := func() {
		var m core.Msg
		if err := meta.EncodeDrain(ctx.Pool, runGroup, 7, &meta.DrainAsk{Term: 1, Volume: vol, Inode: 5}, &m); err != nil {
			t.Fatal(err)
		}
		g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Msg: m}, out)
	}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	drain()
	before = flushes()
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	drain()
	if after = flushes(); g.cfg.Pool != 0 {
		t.Fatalf("the mount's pool is %d", g.cfg.Pool)
	}
	return before, after
}

// A drain whose read fails is answered to nobody, and the owner asks again, so the machine still claims what it wrote, and the entry says
// so again: state in, 100 bytes written that no commit carried, and a drain that cuts them, its reply an error; state out, the
// claim and the entry alike, so that a successor shows the size the daemon did.
func TestADrainWhoseReadFailsLeavesTheEntryAsTheMachinesClaim(t *testing.T) {
	h := newMount(t, keptConfig(t))
	a := h.m.cfg.Kept.(*area)
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	ask := h.ask(ino)
	ask.Cuts, ask.Ctime = true, h.m.nodes[ino].wctime+1
	h.held = true
	h.m.Drain(&h.ctx, ask, &h.out)
	h.serve()
	h.chunksLand()
	for len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
	}
	h.held = false
	h.serve()
	n := h.m.nodes[ino]
	if n.draining || !uncommitted(n) {
		t.Fatalf("the drain goes on: %t; the machine claims the size up to %d", n.draining, n.written)
	}
	if e := a.entries[n.entry.Index]; e.End != 100 {
		t.Errorf("the machine claims the size up to %d, its entry %+v", n.written, e)
	}
}

// A close that returned leaves no byte to land, though it failed, as another node may write those bytes from then on: state in,
// a buffered write and the successor of the daemon that took it; events, the metadata answers no read until its FLUSH has
// returned, another node writes the same bytes, and the RELEASE follows; state out, the other node's bytes.
func TestAFailedCloseAfterARestartLeavesNoWriteToLandOverAnotherNodes(t *testing.T) {
	f := keptFile(t, 100)
	h := f.c.h
	f.write(0, 100)
	h.takeOver(f.c.a.stateNow(), h.m.cfg.Session)
	h.held = true
	flush := h.sync(fuseproto.OpFlush, f.ino, f.fhs[0])
	for !h.answered(flush) {
		if len(h.reads)+len(h.chunks) == 0 {
			t.Fatal("the close waits for nothing")
		}
		h.chunksLand()
		for len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
		}
		h.serve()
	}
	h.held = false
	other := pattern(100)
	copy(h.data[f.ino], other)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: f.ino, Fh: f.fhs[0], Flags: rdwr}))
	if got := h.data[f.ino][:100]; !bytes.Equal(got, other) {
		t.Fatalf("the closed file's write landed over another node's: %q", got[:4])
	}
}
