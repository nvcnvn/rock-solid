package fsclient

import (
	"bytes"
	"encoding/binary"
	"errors"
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

// A handle opened under a session the mount has left fails EIO, and its release deregisters
// nothing, as the owner closes its open once that session's fence is acknowledged; an open under
// the new session registers under it. The fence drops the kernel's attributes of the file, whose
// size counted the old session's write.
func TestAHandleOfAFencedSessionFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	h.ok(h.write(ino, fh, 0, []byte("before")))
	var out Output
	h.m.SetSession(8, &out)
	if want := fuseproto.AppendInvalInode(nil, ino, -1, 0); !bytes.Equal(out.Replies, want) {
		t.Fatalf("the fence wrote %x to the kernel, want inval_inode of %#x", out.Replies, ino)
	}
	h.errno(h.write(ino, fh, 0, []byte("after the fence")), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 6}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh}}), EIO)
	h.errno(h.fallocate(ino, fh, 0, 1<<20, 0), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpLseek, NodeID: ino, Fh: fh, OpFlags: fuseproto.SeekData}), EIO)
	fh2 := h.open(ino).Fh
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: ino, Fh: fh, OutNodeID: ino, OutFh: fh2, OutOffset: 64, Length: 6}), EIO)
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: ino, Fh: fh2, OutNodeID: ino, OutFh: fh, OutOffset: 64, Length: 6}), EIO)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegOpen || h.regs[0].Session != 8 {
		t.Fatalf("registrations %+v, want one open under session 8", h.regs)
	}
	h.regs = nil
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh2}))
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegRelease || h.regs[0].Session != 8 {
		t.Fatalf("registrations %+v, want one release under session 8", h.regs)
	}
}

// A write a fenced session's handle returned, or completes after the fence, is not committed by a
// flush of a handle of the next session: the owner may have evicted the fenced session for a
// drain it did not answer and purged past the write, which the size would then expose.
func TestAWriteOfAFencedSessionIsNotCommittedUnderTheNext(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.write(ino, fh, 6, []byte("across"))
	h.m.SetSession(8, &Output{})
	h.held = false
	fh2 := h.open(ino).Fh
	for _, c := range h.chunks {
		h.answerChunk(c)
	}
	h.serve()
	h.ok(u)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh2}))
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("a flush under the next session committed size %d", a.Size)
	}
}

// A write of a fenced session's handle waiting for its file's purge fails EIO at the next look:
// the owner may have freed the file once it closed the session's opens, and its purge entry
// stays until the purger runs.
func TestAWriteWaitingForAPurgeAcrossAFenceFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 100)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 40}}))
	h.held = true
	u := h.write(ino, fh, 40, make([]byte, 40))
	h.m.SetSession(8, &Output{})
	for range 2 {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
	}
	h.errno(u, EIO)
}

// A flush of a fenced session's handle that has to read the attributes again after the fence
// fails EIO and commits nothing.
func TestAFlushAcrossAFenceCommitsNothing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	a := h.attr(ino)
	a.AllocEnd++
	h.setAttr(ino, a)
	h.m.SetSession(8, &Output{})
	h.held = false
	for _, s := range h.sent {
		h.answerTxn(s)
	}
	h.serve()
	h.errno(u, EIO)
	if a := h.attr(ino); a.Size != 0 {
		t.Fatalf("the flush committed size %d", a.Size)
	}
}

// A READ whose chunks answer after the session lease ran out is not answered with what they read,
// since an owner may have fenced the session and freed the file meanwhile: it reads again once the
// lease runs, and fails EIO on a handle of a session the mount has left.
func TestAReadAnsweredPastTheLeaseReadsAgain(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("before")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	lapse := func() uint64 {
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 6})
		h.held, h.m.left = false, 0
		for _, c := range h.chunks {
			h.answerChunk(c)
		}
		h.chunks = nil
		h.serve()
		if slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u }) {
			t.Fatal("a read whose chunks answered past the lease was answered")
		}
		h.m.left = meta.SessionLease
		return u
	}
	u := lapse()
	copy(h.data[ino], "after!")
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	if got := h.ok(u); string(got) != "after!" {
		t.Fatalf("the read again found %q", got)
	}
	u = lapse()
	h.m.SetSession(8, &Output{})
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.errno(u, EIO)
}

// A WRITE whose handle's session the mount leaves while it raises alloc_end fails EIO once the
// raise is in, and sends none of its data under the new session.
func TestAWriteWhoseSessionEndsDuringItsRaiseFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.write(ino, fh, core.ChunkSize, []byte("raised"))
	h.m.SetSession(8, &Output{})
	h.held = false
	for len(h.reads)+len(h.sent) > 0 {
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		} else {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		}
		h.serve()
	}
	h.errno(u, EIO)
	if len(h.chunks)+len(h.data[ino]) != 0 {
		t.Fatalf("the write sent %d chunk calls, wrote %q", len(h.chunks), h.data[ino])
	}
}

// A FLUSH or a SETATTR through a handle, polling the purge entry of a file freed once the mount
// left the handle's session, fails EIO rather than wait for the purge, and the request after it
// is served.
func TestAFlushOrSetattrWaitingForAPurgeAcrossAFenceFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(ino, fh uint64) fuseproto.Request
	}{
		{"flush", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}
		}},
		{"setattr", func(ino, fh uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Fh: fh, Size: 100}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, []byte("extends")))
			a := h.attr(ino)
			a.Mtime++
			h.setAttr(ino, a)
			h.lookup(meta.RootInode, "f")
			key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
			h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{End: 1}))}})
			h.held = true
			u := h.send(tc.req(ino, fh))
			h.m.SetSession(8, &Output{})
			for i := 0; i < 10 && len(h.reads)+len(h.openers) > 0; i++ {
				for _, p := range h.openers {
					h.m.OpenerDone(&h.ctx, p.Token, &Creds{Call: CallTruncate}, &h.out)
				}
				rs := h.reads
				h.reads, h.openers = nil, nil
				for _, rd := range rs {
					h.answerRead(rd)
				}
				h.serve()
			}
			h.errno(u, EIO)
			h.held = false
			h.ok(h.lookup(meta.RootInode, "f"))
		})
	}
}

// A FLUSH whose purge poll went out before the mount left its handle's session, its node then
// forgotten, as the fence no longer counts the handle's open, fails EIO at the poll's answer, the
// purge done, rather than read the node (the adoption run's seed 161061273873, issue #100).
func TestAFlushWhosePollIsAnsweredAfterItsFenceAndForgetFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("extends")))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{End: 1}))}})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	for i := 0; i < 10 && !slices.ContainsFunc(h.reads, func(rd Read) bool { return rd.Poll }); i++ {
		rs, ss := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		for _, s := range ss {
			h.answerTxn(s)
		}
		h.serve()
	}
	if len(h.reads) != 1 || !h.reads[0].Poll {
		t.Fatalf("the FLUSH sent %+v, want its purge poll", h.reads)
	}
	h.m.SetSession(8, &Output{})
	h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: ino, NLookup: 1})
	if h.m.nodes[ino] != nil {
		t.Fatalf("node %#x kept after its FORGET", ino)
	}
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.answerRead(h.reads[0])
	h.reads = nil
	h.serve()
	h.errno(u, EIO)
}

// A WRITE past alloc_end through a handle, waiting for a purge that ends after the mount left the
// handle's session, fails EIO at its poll's answer without raising alloc_end under that session.
func TestAWriteWaitingForAPurgeThatEndsAcrossAFenceFails(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, []byte("extends")))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
	h.lookup(meta.RootInode, "f")
	key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(key, meta.AppendPurge(nil, meta.Purge{End: 1}))}})
	before := h.attr(ino).AllocEnd
	h.held = true
	u := h.write(ino, fh, core.ChunkSize, []byte("past it"))
	h.m.SetSession(8, &Output{})
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(key)}})
	h.held = false
	for i := 0; i < 10 && len(h.reads) > 0; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
	}
	h.errno(u, EIO)
	if after := h.attr(ino).AllocEnd; after != before {
		t.Fatalf("alloc_end went from %d to %d under the session the mount left", before, after)
	}
}

// A GETATTR through a handle, sent before the mount leaves the handle's session and finding the
// file freed after, fails EIO, as the handle does, not ENOENT.
func TestAGetattrInFlightAcrossAFenceFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
	h.m.SetSession(8, &Output{})
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.m.ReadDone(&h.ctx, rd.Token, nil, &h.out)
	}
	h.serve()
	h.errno(u, EIO)
}

// An OPEN registered under session 7 and answered after the mount takes 8 fails EIO: the owner
// holds the open as session 7's, which closes at 7's fence, so a handle under 8 could outlive it.
func TestAnOpenAnsweredAfterASessionChangeFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.regs = nil
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	h.m.SetSession(8, &Output{})
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.answerRead(rd)
	}
	h.serve()
	if len(h.regs) != 1 || h.regs[0].Reg != meta.RegOpen || h.regs[0].Session != 7 {
		t.Fatalf("registrations %+v, want one open under session 7", h.regs)
	}
	h.errno(u, EIO)
}

// After a fence the replay keys of later requests name the new session.
func TestARequestAfterAFenceNamesTheNewSession(t *testing.T) {
	h := newMount(t, Config{})
	h.m.SetSession(9, &Output{})
	h.mkdir(meta.RootInode, "d")
	var k meta.Key
	if tx := h.txns[len(h.txns)-1]; meta.DecodeKey(tx.Replay, &k) != nil || k.Session != 9 {
		t.Fatalf("the mkdir's replay key %x names session %d, want 9", tx.Replay, k.Session)
	}
}

// A paused daemon's kernel serves no stale page once the session lease ends: no timeout the daemon
// gave it reaches past the lease, so its next read after another node's write asks for the
// attributes, whose new mtime drops the old pages. Planted, a timeout past the lease serves them.
func TestAPausedClientsKernelServesNoStalePageAfterItsLeaseEnds(t *testing.T) {
	old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, sim.PageSize)
	for _, planted := range []bool{false, true} {
		h := newMount(t, Config{})
		h.m.plant.attrPastLease = planted
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, old))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
		var now core.Tick
		k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
		pump := func() { h.kernel(k, -1) }
		h.m.left = 300_000
		p := k.Process(0)
		p.Open("f", 0)
		pump()
		p.Read(0, sim.PageSize)
		pump()
		if p.Busy() || !bytes.Equal(p.Data, old) {
			t.Fatalf("planted %v: the first read gave %d bytes, busy %v", planted, len(p.Data), p.Busy())
		}
		h.data[ino] = fresh
		a := h.attr(ino)
		a.Mtime += 1e9
		h.setAttr(ino, a)
		now, h.m.left = 400_000, meta.SessionLease
		p.Read(0, sim.PageSize)
		pump()
		if stale := bytes.Equal(p.Data, old); p.Busy() || stale != planted {
			t.Fatalf("planted %v: the read after the lease served the old page: %v, busy %v", planted, stale, p.Busy())
		}
	}
}

// A GETATTR in hand marks its file's attributes expired in the kernel, which a resume's drop spares,
// until the machine gives the file's attributes with a timeout again, here a LOOKUP's.
func TestAGetattrInHandAsksForAttributesUntilAReplyGivesThem(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.held = false
	if !h.m.asksAttr(ino) {
		t.Fatal("a GETATTR fetching asks for no attributes")
	}
	h.lookup(meta.RootInode, "f")
	if h.m.asksAttr(ino) {
		t.Fatal("after a LOOKUP gave the file's attributes, the GETATTR still asks")
	}
}

// A GETATTR the kernel resent to a successor proves nothing of the attributes it holds: the
// predecessor may have given them in another reply after reading it, so a resume drops the file.
func TestAResentGetattrInHandAsksForNoAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	h.unique += 2
	h.m.Request(&h.ctx, h.now, &fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, Unique: h.unique | fuseproto.UniqueResend}, &h.out)
	h.serve()
	h.held = false
	if h.m.Pending() != 1 || h.m.asksAttr(ino) {
		t.Fatalf("%d in hand: a resent GETATTR asks for the file's attributes", h.m.Pending())
	}
}

// No entry or attribute timeout a reply gives reaches past the session lease once the kernel has
// rounded it up to a jiffy and trusted it through that jiffy, two ticks at HZ=100, counting on a
// CLOCK_BOOTTIME slewed 22.6% slow while the lease ends on the raw clock, and one is given while
// the lease has a cache time left.
func TestNoTimeoutReachesPastTheSessionLease(t *testing.T) {
	const twoTicks core.Tick = 20_000
	slowest := func(boot core.Tick) core.Tick { return boot * 1000 / 774 }
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.mkdir(meta.RootInode, "d")
	for _, left := range []core.Tick{2 * cacheTime, cacheTime, 300_000, 30_000, leaseSlack, twoTicks, 1} {
		h.m.left = left
		for _, name := range []string{"f", "d"} {
			e := h.entry(h.lookup(meta.RootInode, name))
			for _, d := range [][2]uint64{{e.EntryValid, uint64(e.EntryValidNsec)}, {e.AttrValid, uint64(e.AttrValidNsec)}} {
				if to := core.Tick(d[0]*1e6 + d[1]/1e3); to != 0 && slowest(to+twoTicks) > left {
					t.Fatalf("%q's entry with %d µs of lease left: %+v", name, left, e)
				}
			}
			if left > cacheTime && e.AttrValid == 0 && e.AttrValidNsec == 0 {
				t.Fatalf("%q's entry with %d µs of lease left gives no attributes: %+v", name, left, e)
			}
		}
	}
}

// A chunk write held while the lease lapsed is never sent under the session the mount takes next:
// the fenced session's write fails, and the new session sends nothing for it.
func TestAWriteHeldUnderAFencedSessionIsNotSentUnderTheNext(t *testing.T) {
	ctx := core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	var out MountOutput
	g.SetSession(&ctx, 7, meta.SessionLease, &out)
	tbl := runTable()
	g.SetMembership(&ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
	g.SetTable(&ctx, &tbl, nil, &out)
	g.SetSession(&ctx, 7, 0, &out)
	g.chunk(&ctx, &ChunkCall{File: g.m.file(5), Data: words(1, 0, 64)})
	out.Reset()
	g.SetSession(&ctx, 8, meta.SessionLease, &out)
	var u chunkstore.Update
	for _, a := range out.Actions {
		frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
		if kind, err := chunkstore.Peek(frame); a.Kind == core.ActNetSend && err == nil && kind == chunkstore.KindWrite {
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("session 7's held write of inode %#x sent under session %d", u.Chunk.Inode, u.Session)
		}
	}
	if len(g.writes) != 0 {
		t.Fatalf("%d writes still held", len(g.writes))
	}
}

// A take fails each Txn held while the lease lapsed once, after the machine holds the new session,
// and holds what their failures ask again until the new lease runs: a failed inode reservation
// that a blocked CREATE asks again for is no longer held onto the list being failed, which looped
// for good (the truncate run's seed 93).
func TestATakeFailsTheTxnsHeldBeforeItOnce(t *testing.T) {
	h := newMount(t, Config{})
	h.held = true
	h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	for i := 0; i < 10 && len(h.sent) == 0 && len(h.reads) > 0; i++ {
		rs := h.reads
		h.reads = nil
		for _, rd := range rs {
			h.answerRead(rd)
		}
		h.serve()
	}
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns sent for the first CREATE, want its inode reservation", len(h.sent))
	}
	ctx := &h.ctx
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.m = h.m
	var out MountOutput
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	tbl := runTable()
	g.SetMembership(ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
	g.SetTable(ctx, &tbl, nil, &out)
	g.SetSession(ctx, 7, 0, &out)
	g.held = append(g.held, h.sent...)
	out.Reset()
	g.SetSession(ctx, 8, 0, &out)
	if len(g.held) != 1 || g.held[0].Token == h.sent[0].Token {
		t.Fatalf("held %+v after the take, want the reservation asked again", g.held)
	}
	g.SetSessions(&gone)
	g.SetSession(ctx, 8, meta.SessionLease, &out)
	if len(g.held) != 0 {
		t.Fatalf("%d Txns still held once the lease runs", len(g.held))
	}
}

// A chunk write the machine makes while the mount takes a new session, as a refused write of the
// old one fails, fails at once rather than go to the old session's client, which the pass abandons,
// freeing the buffer a send of the pass would name; the pass's sends are made only once it ends
// (issue #113).
func TestAWriteMadeWhileTheMountTakesANewSessionSendsNoFreedBuffer(t *testing.T) {
	h := newMount(t, Config{Pool: 1, Grants: granted(1, 2), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.ok(h.write(ino, fh, 0, words(1, 0, 64)))
	h.held = true
	u := h.write(ino, fh, 64, make([]byte, 3*core.BlockSize))
	if len(h.chunks) != 1 || !h.chunks[0].Granted {
		t.Fatalf("chunk writes %+v, want the flush alone", h.chunks)
	}
	ctx := &h.ctx
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.m = h.m
	var out MountOutput
	g.SetSession(ctx, 7, meta.SessionLease, &out)
	tbl := runTable()
	g.SetMembership(ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
	g.SetTable(ctx, &tbl, nil, &out)
	g.refused = append(g.refused, h.chunks[0])
	out.Reset()
	g.SetSession(ctx, 8, meta.SessionLease, &out)
	for _, a := range out.Actions {
		if a.Kind == core.ActNetSend && a.Msg.Buf != core.NoBuf && !ctx.Pool.(*sim.Pool).Valid(a.Msg.Buf) {
			t.Fatalf("a send to %v names a freed buffer", a.Peer)
		}
	}
	h.replies = h.replies[:0]
	h.out.Replies = out.Replies
	h.serve()
	h.errno(u, EIO)
}

// unlistedMount is a mount mapped and leased that resumed session 7 under incarnation 9, planted
// with p, whose drain hands it a drain of inode 5 and which has been handed a resent RELEASE of it.
func unlistedMount(t *testing.T, p plants, handles ...Handle) (ctx *core.Context, g *Mount, out *MountOutput, drain func()) {
	ctx = &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g = NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	g.Resume(7, 9, fuseproto.Params{}, handles, nil, 0)
	out = &MountOutput{}
	g.SetSession(ctx, 7, meta.SessionLease, out)
	g.plant, g.m.plant = p, p
	tbl := runTable()
	plan := meta.Group{ID: runGroup, Start: []byte{meta.SpaceCtl + 1}}
	disks := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	for i := range 3 {
		plan.Voters = append(plan.Voters, meta.Replica{ID: uint64(i) + 1, Node: uint32(i), Disk: metaDisk(i)})
		disks = append(disks, meta.DiskAddr{Disk: metaDisk(i), At: core.NodeID{Node: uint32(i), Loop: 1}})
	}
	g.SetMembership(ctx, []meta.Group{{ID: 1}, plan}, disks, out)
	g.SetTable(ctx, &tbl, nil, out)
	g.SetSession(ctx, 7, meta.SessionLease, out)
	drain = func() {
		var m core.Msg
		if err := meta.EncodeDrain(ctx.Pool, runGroup, 7, &meta.DrainAsk{Term: 1, Volume: vol, Inode: 5}, &m); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Msg: m}, out)
	}
	frame := fuseproto.AppendRequest(nil, &fuseproto.Request{Opcode: fuseproto.OpRelease, Unique: 2 | fuseproto.UniqueResend, NodeID: 5, Fh: 1})
	if err := g.Request(ctx, 0, frame, out); err != nil {
		t.Fatal(err)
	}
	return ctx, g, out, drain
}

// resumedMount is unlistedMount once its node's session table lists its start.
func resumedMount(t *testing.T, p plants, handles ...Handle) (ctx *core.Context, g *Mount, out *MountOutput, drain func()) {
	ctx, g, out, drain = unlistedMount(t, p, handles...)
	g.SetSessions(&chunkstore.SessionTable{Version: 1, Acked: 1, Next: 9, Live: []uint64{7}, Incs: []uint64{9}})
	g.SetSession(ctx, 7, meta.SessionLease, out)
	return ctx, g, out, drain
}

// A resumed mount holding resent attribute requests until Settled drops their file on a resume all
// the same, as the predecessor may have given the file's attributes after reading them, and fails
// each read's or lseek's revalidation among them, GETATTR or STATX, whose answer the kernel
// discards, up to the last one's unique; a stat's, whose answer its caller gets either way, it
// serves. The state before the drop keeps the Sleep from before the suspend, for a successor of a
// crash before the drop to drop the file again, and the one after it moves it to the resume's clocks.
func TestAResumeDropsAFileWhoseHeldGetattrWasResent(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{}, Handle{Fh: 3, Ino: 6})
	for _, r := range []fuseproto.Request{
		{Opcode: fuseproto.OpGetattr, Unique: 4 | fuseproto.UniqueResend, NodeID: 6, OpFlags: fuseproto.GetattrFh, Fh: 3},
		{Opcode: fuseproto.OpStatx, Unique: 5 | fuseproto.UniqueResend, NodeID: 6, OpFlags: fuseproto.GetattrFh, Fh: 3},
		{Opcode: fuseproto.OpGetattr, Unique: 7 | fuseproto.UniqueResend, NodeID: 6},
	} {
		if err := g.Request(&core.Context{Now: 1}, 0, fuseproto.AppendRequest(nil, &r), out); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	g.m.changed = false
	g.Resumed(out)
	if want := fuseproto.AppendInvalInode(nil, 6, -1, 0); len(g.waiting) != 4 || !bytes.Equal(out.Replies, want) {
		t.Fatalf("%d held, replies %x, want %x", len(g.waiting), out.Replies, want)
	}
	var order []string
	ctx.Slept = core.ResumeThreshold
	g.Flush(ctx, out, func(Opener) *Creds { return nil }, func() {
		order = append(order, fmt.Sprintf("state slept %d", g.Sleep().Slept))
	}, func([]byte) { order = append(order, "reply") })
	if want := []string{"state slept 0", "reply", fmt.Sprintf("state slept %d", core.ResumeThreshold)}; !slices.Equal(order, want) {
		t.Fatalf("the drop flushed as %v, not %v", order, want)
	}
	if hs := g.Handles(nil); len(hs) != 1 || hs[0].AttrLost != 5 {
		t.Fatalf("the state lists %+v, not the revalidations failed up to 5", hs)
	}
}

// A mount that resumed its predecessor's session writes under its new incarnation, and until
// Settled holds the kernel's requests, a RELEASE included, and answers no drain: the
// predecessor's chunk writes may still land, so none of its files may close.
func TestAResumedMountClosesNothingUntilSettled(t *testing.T) {
	ctx, g, out, drain := resumedMount(t, plants{})
	drain()
	if len(g.waiting) != 1 || g.m.Pending() != 0 || len(out.Actions) != 0 {
		t.Fatalf("unsettled: %d requests held, %d in hand, actions %+v", len(g.waiting), g.m.Pending(), out.Actions)
	}
	g.Settled()
	out.Reset()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	if len(g.waiting) != 0 || len(out.Replies) == 0 {
		t.Fatalf("settled: %d requests held, replies %q", len(g.waiting), out.Replies)
	}
	if drain(); g.m.Pending() != 1 {
		t.Fatal("settled: a drain not taken")
	}
	g.chunk(ctx, &ChunkCall{File: g.m.file(5), Data: words(1, 0, 64)})
	var u chunkstore.Update
	for _, a := range out.Actions {
		frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
		if kind, err := chunkstore.Peek(frame); a.Kind == core.ActNetSend && err == nil && kind == chunkstore.KindWrite {
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil || u.Session != 7 || u.Incarnation != 9 {
				t.Fatalf("a write of the resumed session as %d.%d: %v", u.Session, u.Incarnation, err)
			}
			return
		}
	}
	t.Fatal("no chunk write sent")
}

// A resumed mount knows none of its predecessor's opens, so a re-registration it ended before
// Settled would tell a new owner the session holds none of them, and the owner could purge an
// unlinked file the predecessor's late chunk write still lands on: it answers no new owner's ask
// until Settled, as for a drain.
func TestAResumedMountReregistersNothingUntilSettled(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{})
	var m core.Msg
	if err := meta.EncodeReclaim(ctx.Pool, runGroup, 7, 2, &m); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	g.OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Msg: m}, out)
	if acts := slices.DeleteFunc(out.Actions, greeting); len(acts) != 0 {
		t.Fatalf("unsettled: a new owner's ask answered with %+v", acts)
	}
}

// greeting reports whether a is the meta router's greeting of a voter, a Read under token 0.
func greeting(a core.Action) bool {
	_, kind, token, _ := meta.Peek(&a.Msg)
	return a.Kind == core.ActNetSend && kind == meta.KindRead && token == 0
}

// Planted noIncFence (purge's neg-no-incarnation-fence), a resumed mount serves the resent RELEASE
// and takes the drain before its incarnation is acknowledged, which the unplanted test refuses.
func TestAResumedMountPlantedWithNoIncarnationFenceClosesAtOnce(t *testing.T) {
	_, g, out, drain := resumedMount(t, plants{noIncFence: true})
	if len(g.waiting) != 0 || len(out.Replies) == 0 {
		t.Fatalf("planted: %d requests held, replies %q", len(g.waiting), out.Replies)
	}
	if drain(); g.m.Pending() != 1 {
		t.Fatal("planted: no drain taken before Settled")
	}
}

// A late answer to a chunk write of an earlier start of the process answers no write of this one.
// A restarted daemon keeps its node's address, and a device answers there a write the dead start
// sent, as one parked for a session table, so each start's chunk client numbers its requests from
// a base its start names (NewMount's inc), as its meta client does.
func TestAnEarlierStartsChunkReplyAnswersNoWriteOfTheNext(t *testing.T) {
	var first core.RequestID
	for inc := uint64(1); inc <= 2; inc++ {
		ctx := core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
		g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, inc)
		var out MountOutput
		g.SetSession(&ctx, 6+inc, meta.SessionLease, &out)
		tbl := runTable()
		g.SetMembership(&ctx, nil, []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}, &out)
		g.SetTable(&ctx, &tbl, nil, &out)
		out.Reset()
		g.chunk(&ctx, &ChunkCall{File: g.m.file(5), Data: words(inc, 0, 64)})
		var u chunkstore.Update
		for _, a := range out.Actions {
			frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
			if kind, err := chunkstore.Peek(frame); a.Kind != core.ActNetSend || err != nil || kind != chunkstore.KindWrite {
				continue
			}
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
				t.Fatal(err)
			}
			if inc == 1 {
				first = u.ID
				continue
			}
			ev := core.Event{Kind: core.EvNetRecv, Peer: a.Peer}
			rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: first, Version: chunkstore.MakeVersion(1, 1)}
			ev.Msg.Len = uint16(len(chunkstore.AppendResponse(ev.Msg.Body[:0], &rp)))
			out.Reset()
			g.OnEvent(&ctx, &ev, &out)
			if g.cl.Pending() != 1 {
				t.Fatalf("start 1's reply to write %d answered start 2's write %d", first, u.ID)
			}
			return
		}
	}
	t.Fatal("start 2 sent no chunk write")
}

// An open whose LOOKUP is answered before a fence, its size counting the old session's write, and
// whose OPEN after: the take drops the kernel's attributes, so a READ through the handle answered
// short of that size does not cut it and make the kernel discard the answer to another open's
// LOOKUP, sent before, with the size another node's close committed since.
func TestAnOpenStraddlingAFenceSeesTheSizeAnotherNodeCommitted(t *testing.T) {
	page := bytes.Repeat([]byte{1}, sim.PageSize)
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, page))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.write(ino, fh, sim.PageSize, page))
	var now core.Tick
	k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
	pump := func(frames int) { h.kernel(k, frames) }
	h.m.left = meta.SessionLease
	pump(-1)
	p := k.Process(0)
	p.Open("f", 0)
	pump(1)
	h.m.SetSession(8, &h.out)
	h.serve()
	h.deliver(k)
	pump(-1)
	if p.Busy() {
		t.Fatal("the open across the fence did not end")
	}
	three := bytes.Repeat([]byte{2}, 3*sim.PageSize)
	h.data[ino] = three
	a := h.attr(ino)
	a.Size, a.Mtime = 3*sim.PageSize, a.Mtime+1e9
	h.setAttr(ino, a)
	p.Read(sim.PageSize, sim.PageSize)
	q := k.Process(1)
	q.Open("f", 0)
	pump(-1)
	q.Read(0, 3*sim.PageSize)
	pump(-1)
	if q.Busy() || !bytes.Equal(q.Data, three) {
		t.Fatalf("the open after another node's close read %d bytes, want %d", len(q.Data), len(three))
	}
}

// A write() the kernel sends as two WRITEs, its first ending a page it does not hold, returns the
// first's bytes when a fence fails the second, and the close after it fails EIO (issue #84).
func TestAWriteSplitByAFenceReturnsShortAndItsCloseFails(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	var now core.Tick
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.NewMount(func() core.Tick { return now }, hist)
	pump := func(frames int) { h.kernel(k, frames) }
	h.m.left = meta.SessionLease
	pump(-1)
	p := k.Process(0)
	p.Open("f", 2)
	pump(-1)
	const head = 0x34d
	p.Write(sim.PageSize-head, make([]byte, head+sim.PageSize))
	pump(1)
	h.m.SetSession(8, &h.out)
	h.serve()
	h.deliver(k)
	pump(-1)
	p.Close()
	pump(-1)
	ops := hist.Ops()
	w, c := ops[len(ops)-2], ops[len(ops)-1]
	if w.Output[0] != 0 || w.Output[1] != head || c.Output[0] != uint64(EIO) {
		t.Fatalf("the write returned errno %d after %#x bytes and the close errno %d, want %#x bytes and EIO", w.Output[0], w.Output[1], c.Output[0], head)
	}
}

// kernel serves the requests k sends, at most frames of them unless frames is negative, and
// writes the machine's replies to k.
func (h *mount) kernel(k *sim.Mount, frames int) {
	for ; frames != 0; frames-- {
		fr, ok := k.Read()
		if !ok {
			return
		}
		h.frame(k, fr)
	}
}

// frame serves request fr that k sent and writes the machine's replies to k, ENOSYS to an opcode
// the codec does not decode, as the mount answers.
func (h *mount) frame(k *sim.Mount, fr []byte) {
	if h.noPID {
		binary.LittleEndian.PutUint32(fr[32:], 0)
	}
	var rq fuseproto.Request
	switch err := fuseproto.Decode(fr, &rq); {
	case errors.Is(err, fuseproto.ErrOpcode):
		h.replies = append(h.replies[:0], fuseproto.AppendError(nil, rq.Unique, fuseproto.ENOSYS))
		h.deliver(k)
		return
	case err != nil:
		h.t.Fatal(err)
	}
	if rq.Opcode == fuseproto.OpRead {
		h.kreads++
	}
	h.replies = h.replies[:0]
	if rq.Opcode == fuseproto.OpInit {
		o, err := Negotiate(&rq.Init)
		if err != nil {
			h.t.Fatal(err)
		}
		h.replies = append(h.replies, fuseproto.AppendInit(nil, rq.Unique, &o))
	} else {
		h.m.Request(&h.ctx, h.now, &rq, &h.out)
		h.serve()
	}
	h.deliver(k)
}

// deliver writes the machine's replies to kernel k.
func (h *mount) deliver(k *sim.Mount) {
	for _, b := range h.replies {
		if err := k.Write(b); err != nil {
			h.t.Fatal(err)
		}
	}
	h.replies = h.replies[:0]
}

// A resumed mount numbers its handles from its incarnation, a start time above every handle its
// predecessor gave the kernel, which may still release them: none is taken for one of its own.
func TestAResumedMountsHandlesAreAboveItsPredecessors(t *testing.T) {
	_, g, _, _ := resumedMount(t, plants{})
	if fh := g.m.handle(5, true); fh <= 9 {
		t.Fatalf("the resumed mount's first handle is %d", fh)
	}
}

// A process holding a lock of a session the mount has left still relies on it, though the
// fence freed its key for another node: until it lets go, the mount changes nothing, as the
// process may write through a file it opened under the next session (issue #73, an appender's
// line landed over another node's acknowledged one).
func TestAMountChangesNothingWhileALockOfItsLeftSessionIsHeld(t *testing.T) {
	for _, flock := range []bool{true, false} {
		h := newMount(t, Config{})
		lock, lfh := h.create(meta.RootInode, "lock")
		data, dfh := h.create(meta.RootInode, "data")
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
		h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, flock)))
		h.m.SetSession(8, &h.out)
		h.serve()
		fh := h.open(data).Fh
		h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
		if why := h.m.Refusing(); !strings.HasPrefix(why, "pid 1 may rely on a lock of inode ") {
			t.Fatalf("refusing %q", why)
		}
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("d"), Mode: 0o755}), EIO)
		h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: lock, Fh: lfh, LockOwner: 2}), EIO)
		h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
		if flock {
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: lock, Fh: lfh, LockOwner: 1, OpFlags: fuseproto.ReleaseFlockUnlock}))
		} else {
			h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: lock, Fh: lfh, LockOwner: 1})
		}
		h.ok(h.write(data, fh, 0, []byte("10 42103\n")))
		if why := h.m.Refusing(); why != "" {
			t.Fatalf("refusing %q once let go", why)
		}
	}
}

// An OPEN with O_TRUNC truncates the file it opens, so a mount whose process relies on a lock of a
// session it left refuses it too.
func TestAMountTruncatesNothingWhileALockOfItsLeftSessionIsHeld(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.write(data, dfh, 0, []byte("11 48714\n")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: data, Fh: dfh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, wholeFile, fuseproto.LockWrite, true)))
	h.m.SetSession(8, &h.out)
	h.serve()
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: data, Flags: 1 | oTrunc}), EIO)
	if got := h.read(data, h.open(data).Fh, 0, 64); string(got) != "11 48714\n" {
		t.Fatalf("read %q", got)
	}
}

// A process unlocking part of its lock still relies on the rest: a fence while that unlock is in
// flight keeps the lock as left.
func TestAPartialUnlockInFlightAtAFenceLeavesTheRestLeft(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, 9, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 10, wholeFile, fuseproto.LockRead, false)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 0, 9, fuseproto.LockUnlock, false))
	h.held = false
	if len(h.reads)+len(h.sent) == 0 {
		t.Fatal("the unlock is not in flight")
	}
	h.reads, h.sent = nil, nil
	h.m.SetSession(8, &h.out)
	h.serve()
	fh := h.open(data).Fh
	h.errno(h.write(data, fh, 0, []byte("10 42102\n")), EIO)
}

// A process that locked bytes of a file lets go of a left lock by unlocking those bytes, as it
// would its lock: a mount kept refusing changes until it closed the file would stay refusing
// under a process that keeps its files open.
func TestALeftLockIsLetGoOfByUnlockingItsBytes(t *testing.T) {
	h := newMount(t, Config{})
	lock, lfh := h.create(meta.RootInode, "lock")
	data, dfh := h.create(meta.RootInode, "data")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: data, Fh: dfh}))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 10, 19, fuseproto.LockWrite, false)))
	h.ok(h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 30, 39, fuseproto.LockRead, false)))
	h.m.SetSession(8, &h.out)
	h.serve()
	fh := h.open(data).Fh
	for _, b := range [][2]uint64{{10, 14}, {30, 39}, {0, 9}} {
		h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, b[0], b[1], fuseproto.LockUnlock, false))
		h.errno(h.write(data, fh, 0, []byte("x")), EIO)
	}
	h.send(lk(fuseproto.OpSetlk, lock, lfh, 1, 15, 19, fuseproto.LockUnlock, false))
	h.ok(h.write(data, fh, 0, []byte("x")))
}

// A mount's session history names the session before its own and when it learned that one was
// fenced, which status and explain mount show: in bug84 and bug89 nothing said a mount's session had
// changed under it. A session the mount left without a fence has no fence time.
func TestAMountsHistoryNamesTheFencedSessionBeforeIt(t *testing.T) {
	ctx := core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
	var out MountOutput
	g.SetSession(&ctx, 7, meta.SessionLease, &out)
	if h := g.History(); h != (SessionHistory{Took: 1}) {
		t.Fatalf("first session: %+v", h)
	}
	g.lose(50)
	ctx.Now = 80
	g.SetSession(&ctx, 8, meta.SessionLease, &out)
	if h := g.History(); h != (SessionHistory{Took: 80, Previous: 7, Fenced: 50}) {
		t.Fatalf("after a fence: %+v", h)
	}
	ctx.Now = 90
	g.SetSession(&ctx, 9, meta.SessionLease, &out)
	if h := g.History(); h != (SessionHistory{Took: 90, Previous: 8}) {
		t.Fatalf("after a move without a fence: %+v", h)
	}
}
