package fsclient

import (
	"bytes"
	"errors"
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

func dsyncReq(ino, fh, off uint64, data []byte, flags uint32) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: uint32(len(data)), Data: data, Flags: 0o40000 | openDsync | flags}
}

// landChunks answers every chunk call in hand, and those they lead to.
func (h *mount) landChunks() {
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
}

// An append under the file's lock whose daemon stops after its commit applied, before its answer,
// lands once: the kernel sends the WRITE again to the successor.
func TestAResentSyncedAppendUnderALockLandsOnce(t *testing.T) {
	// The daemon stops before the commit's answer came, or between writing its state and its reply.
	for _, answered := range []bool{false, true} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.send(dsyncReq(ino, fh, 0, []byte("aaaa"), openAppend)))

		h.held = true
		r := dsyncReq(ino, fh, 4, []byte("bbbb"), openAppend)
		r.Unique = h.send(r)
		h.landChunks()
		if answered {
			h.answerTxn(h.sent[0])
			h.sent, h.out = nil, Output{}
		} else {
			h.drainHeld()
		}
		if a := h.attr(ino); a.Size != 8 {
			t.Fatalf("setup: size %d", a.Size)
		}
		hs, ls := h.m.Handles(nil), h.m.Locks(nil)
		h.held = false
		h.successor(hs, ls)
		errno, _ := h.reply(h.resend(r))
		h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
		if a := h.attr(ino); a.Size != 8 || !bytes.Equal(h.data[ino][:a.Size], []byte("aaaabbbb")) {
			t.Errorf("commit's answer in %t: resent WRITE answered errno %d, the file holds %q, want aaaabbbb", answered, errno, h.data[ino][:a.Size])
		}
	}
}

// A synced WRITE in hand when the daemon stops is sent again whole: nothing acknowledged was lost.
// Counted as acknowledged once its bytes landed, the resent one or the next fdatasync fails.
func TestAResentSyncedWriteThatLosesNothingSucceeds(t *testing.T) {
	for _, owed := range []bool{false, true} {
		failed := 0
		for at := range 3 {
			for _, size := range []int{0, 8} {
				h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
				h.m.plant.syncOwed = owed
				ino, fh := h.create(meta.RootInode, "f")
				if size > 0 {
					h.ok(h.send(dsyncReq(ino, fh, 0, make([]byte, size), 0)))
				}
				h.held = true
				r := dsyncReq(ino, fh, 0, []byte("bbbb"), 0)
				r.Unique = h.send(r)
				if at > 0 {
					h.landChunks()
				}
				if at == 2 {
					h.drainHeld()
				}
				hs := h.m.Handles(nil)
				h.held, h.chunks = false, nil
				h.successor(hs, nil)
				errno, _ := h.reply(h.resend(r))
				next, _ := h.reply(h.datasync(ino, fh))
				if errno == 0 && next == 0 {
					continue
				}
				if failed++; !owed {
					t.Errorf("stopped at %d, size before %d, handed over %+v: resent WRITE errno %d, next fdatasync %d; stored %q", at, size, hs, errno, next, h.data[ino])
				}
			}
		}
		if owed && failed == 0 {
			t.Error("the planted bug failed no write")
		}
	}
}

// Once space is back a program that writes through O_DSYNC, and so never calls fsync, writes again.
func TestASyncedWriterRecoversFromAFullPool(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	u := h.dsyncWrite(ino, fh, 0, words(1, 0, 8))
	h.held = false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: h.chunks[0].Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.chunks = nil
	h.serve()
	h.errno(u, ENOSPC)
	for i := range 3 {
		errno, _ := h.reply(h.dsyncWrite(ino, fh, 0, words(uint64(i+2), 0, 8)))
		if errno != 0 {
			t.Errorf("write %d after space came back: errno %d, stored and committed %t", i, errno, bytes.Equal(h.data[ino][:8], words(uint64(i+2), 0, 8)))
		}
	}
}

// Many synced writes and fdatasyncs in hand at once: whichever is answered, its own bytes and an
// mtime past the one before it are stored.
func TestEachSyncOfManyIsCovered(t *testing.T) {
	for _, wb := range []int{0, 1 << 20} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: wb})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 64<<10)))
		h.ok(h.datasync(ino, fh))
		seen := h.attr(ino).Mtime
		h.held = true
		type sync struct {
			u, off uint64
			data   []byte
		}
		var ss []sync
		for i := range uint64(6) {
			d := words(i+1, int64(i*4096), 4096)
			ss = append(ss, sync{h.dsyncWrite(ino, fh, i*4096, d), i * 4096, d})
		}
		checked := map[uint64]bool{}
		check := func() {
			for _, s := range ss {
				for _, b := range h.replies {
					if le.Uint64(b[8:]) != s.u || checked[s.u] {
						continue
					}
					checked[s.u] = true
					if le.Uint32(b[4:]) != 0 || !bytes.Equal(h.data[ino][s.off:s.off+4096], s.data) || h.attr(ino).Mtime <= seen || h.m.nodes[ino].wb.base != h.m.nodes[ino].wb.hi && h.m.nodes[ino].wb.base <= s.off {
						t.Errorf("wb %d: %d answered uncovered", wb, s.u)
					}
				}
			}
		}
		for i := 0; i < 200 && len(checked) < len(ss); i++ {
			switch {
			case len(h.chunks) > 0:
				k := len(h.chunks) - 1
				c := h.chunks[k]
				h.chunks = h.chunks[:k]
				h.answerChunk(c)
			case len(h.reads) > 0:
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			case len(h.sent) > 0:
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.answerTxn(s)
			}
			h.serve()
			check()
		}
		if len(checked) != len(ss) || h.m.Pending() != 0 {
			t.Errorf("wb %d: %d of %d answered, %d in hand", wb, len(checked), len(ss), h.m.Pending())
		}
	}
}

// The commit of a synced WRITE applied, its answer lost, and sent again: over another node's
// utimes or truncate it leaves a state some order of the two calls gives.
func TestASyncedWritesCommitSentTwice(t *testing.T) {
	for _, off := range []uint64{0, 6} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, []byte("01234567")))
		h.ok(h.datasync(ino, fh))
		h.held = true
		h.now += 1e9
		u := h.dsyncWrite(ino, fh, off, []byte("abcd"))
		h.landChunks()
		if len(h.sent) != 1 {
			t.Fatalf("%d Txns in hand", len(h.sent))
		}
		s := h.sent[0]
		h.sent = nil
		if r := h.apply(s.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		a := h.attr(ino)
		b := a
		b.Mtime, b.Ctime = 5, a.Ctime+1
		h.setAttr(ino, b)
		h.held = false
		h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		h.serve()
		h.ok(u)
		c := h.attr(ino)
		if c.Size != a.Size || c.Mtime < a.Mtime {
			t.Errorf("off %d: %+v", off, c)
		}
	}
}

// A fence at each point of a synced WRITE answers EIO, never success, and commits nothing.
func TestAFenceWhileASyncedWriteIsInHand(t *testing.T) {
	for at := range 3 {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		before := h.attr(ino)
		h.held = true
		u := h.dsyncWrite(ino, fh, 0, []byte("abcd"))
		fence := func() { h.m.SetSession(9, &h.out); h.serve() }
		if at == 0 {
			fence()
		}
		h.landChunks()
		if at == 1 {
			fence()
		}
		h.held = false
		for _, s := range h.sent {
			if at == 2 {
				fence()
			}
			h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
		}
		h.serve()
		errno, _ := h.reply(u)
		if errno != int32(EIO) || h.attr(ino) != before || h.m.Pending() != 0 {
			t.Errorf("fence at %d: errno %d, attr %+v, pending %d", at, errno, h.attr(ino), h.m.Pending())
		}
	}
}

// A drain that comes while a synced WRITE is in hand ends, and so does the WRITE.
func TestADrainBesideASyncedWrite(t *testing.T) {
	for at := range 4 {
		for _, wb := range []int{0, 1 << 20} {
			h := newMount(t, Config{Grants: granted(0, 8), WriteBack: wb})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, []byte("01234567")))
			h.ok(h.datasync(ino, fh))
			h.held = true
			drain := func() { h.m.Drain(&h.ctx, &meta.DrainAsk{Inode: ino, Term: 1, ID: 1}, &h.out); h.serve() }
			if at == 0 {
				drain()
			}
			u := h.dsyncWrite(ino, fh, 6, []byte("abcd"))
			if at == 1 {
				drain()
			}
			for i := 0; i < 50 && h.m.Pending() > 0; i++ {
				h.landChunks()
				if at == 2 && i == 0 {
					drain()
				}
				h.settle()
				if at == 3 && i == 0 {
					drain()
				}
			}
			if h.m.Pending() != 0 {
				t.Errorf("drain at %d, wb %d: %d requests stuck", at, wb, h.m.Pending())
				continue
			}
			h.ok(u)
			if a := h.attr(ino); a.Size != 10 || !bytes.Equal(h.data[ino][:10], []byte("012345abcd")) {
				t.Errorf("drain at %d, wb %d: size %d, %q", at, wb, a.Size, h.data[ino])
			}
		}
	}
}

// A synced WRITE that fills its chunk, and so flushed it itself, fails when that flush does; so does
// one through a handle opened for direct I/O, and one with arm64's O_DIRECT.
func TestASyncedWriteOfEachKindIsCommittedOrFails(t *testing.T) {
	for name, flags := range map[string]uint32{"x86": 0o40000 | openDsync, "arm64": 0o200000 | openDsync, "direct handle": openDsync, "direct handle, O_SYNC": openDsync | 0o4000000} {
		for _, full := range []bool{false, true} {
			h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 16 << 20})
			ino, fh := h.create(meta.RootInode, "f")
			if name[0] == 'd' {
				h.m.handles[fh].direct = true
			}
			off := uint64(core.ChunkSize - 4096)
			h.ok(h.write(ino, fh, 0, []byte("x")))
			h.ok(h.datasync(ino, fh))
			before := h.attr(ino)
			h.held = full
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: off, Size: 4096, Data: words(3, int64(off), 4096), Flags: flags})
			if !full {
				h.ok(u)
				if a := h.attr(ino); a.Size != core.ChunkSize || a.Mtime <= before.Mtime {
					t.Errorf("%s: answered with %+v stored", name, a)
				}
				continue
			}
			for i := 0; i < 20 && h.m.Pending() > 0; i++ {
				for len(h.chunks) > 0 {
					c := h.chunks[0]
					h.chunks = h.chunks[1:]
					if c.Read {
						h.answerChunk(c)
					} else {
						h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
					}
					h.serve()
				}
				h.settle()
			}
			h.errno(u, ENOSPC)
		}
	}
}

// A READ behind a synced WRITE in hand is answered.
func TestAReadBehindASyncedWriteIsAnswered(t *testing.T) {
	for _, wb := range []int{0, 1 << 20} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: wb})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
		h.ok(h.datasync(ino, fh))
		h.held = true
		u := h.dsyncWrite(ino, fh, 0, words(4, 0, 8))
		r := h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 8})
		for i := 0; i < 20 && h.m.Pending() > 0; i++ {
			h.landChunks()
			h.settle()
		}
		h.ok(u)
		if got := h.ok(r); !bytes.Equal(got, words(4, 0, 8)) {
			t.Errorf("wb %d: read %x", wb, got)
		}
	}
}

// A direct call past the end whose first WRITE landed and committed by itself, and whose second failed,
// leaves that first part at its place once the kernel undid it, and what was there before.
func TestAFailedSyncedCallKeepsTheFileBeforeIt(t *testing.T) {
	for _, app := range []bool{false, true} {
		for _, call := range []Call{CallWrite, CallUnknown} {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
			h.ok(h.datasync(ino, fh))
			if app {
				h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
			}
			rs := pieces(ino, fh, pieceLen, words(2, 0, 2*pieceLen))
			for i := range rs {
				rs[i].Flags |= openDsync
				if !app {
					rs[i].Flags &^= openAppend
				}
			}
			h.failDirect(rs, 1, 2)
			errno, size := h.cut(ino, fh, pieceLen, call)
			if (errno == int32(EIO)) != (call == CallUnknown) || size != 2*pieceLen {
				t.Errorf("append %t, call %d: the kernel's truncate answered %d and left %d bytes, want %d", app, call, errno, size, 2*pieceLen)
			}
			if d := h.data[ino]; !bytes.Equal(d[:pieceLen], words(1, 0, pieceLen)) || !bytes.Equal(d[pieceLen:2*pieceLen], words(2, 0, pieceLen)) {
				t.Errorf("append %t, call %d: a page is not what was written there", app, call)
			}
		}
	}
}

// Nor does the undoing take what another node committed past the call, before it or between its WRITEs,
// though the first committed on top.
func TestAFailedSyncedCallLeavesAnotherNodesGrowth(t *testing.T) {
	for _, between := range []bool{false, true} {
		h := newMount(t, Config{})
		h.ctx.Now = 1
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
		h.ok(h.datasync(ino, fh))
		b := otherNode(h)
		bfh := b.open(ino).Fh
		grow := func() {
			b.ok(b.write(ino, bfh, pieceLen, words(9, 0, 4*pieceLen)))
			b.ok(b.datasync(ino, bfh))
		}
		first, second := directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)
		first.Flags |= openDsync
		second.Flags |= openDsync
		if !between {
			grow()
		}
		h.ok(h.send(first))
		if between {
			grow()
		}
		h.failDirect([]fuseproto.Request{second}, 0, 1)
		errno, size := h.cut(ino, fh, pieceLen, CallWrite)
		if errno != 0 || size != 5*pieceLen || !bytes.Equal(h.data[ino][4*pieceLen:5*pieceLen], words(9, 0, 4*pieceLen)[3*pieceLen:]) {
			t.Errorf("between %t: the kernel's truncate answered %d and left %d bytes, want another node's %d", between, errno, size, 5*pieceLen)
		}
	}
}

// Nor does it leave the mount counting the parts taken back as answered: a synced WRITE in hand when
// the daemon then crashes was never answered, so no handle lost one.
func TestAFailedCallTakenBackLeavesNoLossToReport(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
	h.ok(h.datasync(ino, fh))
	h.failDirect([]fuseproto.Request{directAt(ino, fh, pieceLen), directAt(ino, fh, 2*pieceLen)}, 1, 2)
	if errno, size := h.cut(ino, fh, pieceLen, CallWrite); errno != 0 || size != pieceLen {
		t.Fatalf("the kernel's truncate answered %d and left %d bytes", errno, size)
	}
	h.held = true
	h.dsyncWrite(ino, fh, pieceLen, words(3, 0, pieceLen))
	h.landChunks()
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns in hand", len(h.sent))
	}
	for _, x := range h.m.Handles(nil) {
		if x.Lost {
			t.Errorf("%+v lost a write that was never answered", x)
		}
	}
}

// Each way a node's claim on plain writes ends short of a commit ends their mark as answered too: a synced
// WRITE in hand when the daemon then dies was never answered, so no handle lost one.
func TestWhatEndsAClaimEndsItsMarkAsAnswered(t *testing.T) {
	for name, ends := range map[string]func(h *mount, ino, fh uint64) uint64{
		"a new session (lower)": func(h *mount, ino, fh uint64) uint64 {
			h.m.SetSession(8, &h.out)
			h.serve()
			return h.open(ino).Fh
		},
		"another node's truncate (drain)": func(h *mount, ino, fh uint64) uint64 {
			h.m.Drain(&h.ctx, &meta.DrainAsk{Inode: ino, Term: 1, ID: 1, Cuts: true, Ctime: 1 << 62}, &h.out)
			h.serve()
			return fh
		},
		"its own ftruncate (setattr)": func(h *mount, ino, fh uint64) uint64 {
			if errno, size := h.cut(ino, fh, 8, CallTruncate); errno != 0 || size != 8 {
				h.t.Fatal(errno, size)
			}
			return fh
		},
	} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 16)))
		fh = ends(h, ino, fh)
		h.held = true
		// From the end the claim left, as a gap would be settled first.
		off := h.attr(ino).Size
		h.dsyncWrite(ino, fh, off, words(2, int64(off), 24))
		for i := 0; i < 20 && (len(h.chunks) > 0 || len(h.reads) > 0); i++ {
			h.landChunks()
			if len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
				h.serve()
			}
		}
		n := h.m.nodes[ino]
		if len(h.sent) != 1 || n.written != off+24 {
			t.Fatalf("%s: %d Txns in hand, %d bytes counted", name, len(h.sent), n.written)
		}
		for _, x := range h.m.Handles(nil) {
			if x.Fh == fh && x.Lost {
				t.Errorf("%s: %+v lost a write that was never answered (acked %d, size %d)", name, x, n.acked, n.attr.Size)
			}
		}
	}
}

// A ring's synced WRITE past the end whose commit fails is a failed direct write: the kernel's truncate
// after it, whose caller can't be told, answers EIO and cuts nothing.
func TestASyncedWriteWhoseCommitFailsIsAFailedDirectWrite(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.ok(h.datasync(ino, fh))
	h.held = true
	u := h.dsyncWrite(ino, fh, 4096, words(2, 4096, 4096))
	h.landChunks()
	s := h.sent[0]
	h.sent, h.held = nil, false
	h.m.TxnDone(&h.ctx, s.Token, nil, errors.New("refused"), &h.out)
	h.serve()
	h.errno(u, EIO)
	h.m.nodes[ino].told = 8192
	if errno, size := h.cut(ino, fh, 4096, CallUnknown); errno != int32(EIO) {
		t.Errorf("the truncate answered %d, size %d", errno, size)
	}
}

// A READ that waits for a synced WRITE's bytes is sent once they landed, not once they are committed.
func TestAReadDoesNotWaitForTheCommit(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.ok(h.datasync(ino, fh))
	h.held = true
	h.dsyncWrite(ino, fh, 0, words(4, 0, 8))
	h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 8})
	c := h.chunks[0]
	h.chunks = h.chunks[1:]
	h.answerChunk(c)
	h.serve()
	if len(h.chunks) != 1 || !h.chunks[0].Read {
		t.Errorf("%d chunk calls in hand once the WRITE's bytes landed, want the READ's", len(h.chunks))
	}
}

// A synced WRITE never asks for a grant of buffer space it could not use.
func TestASyncedWriteAsksForNoGrant(t *testing.T) {
	g := granted(0, 8)
	h := newMount(t, Config{Grants: g, WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.dsyncWrite(ino, fh, 0, words(4, 0, 4096)))
	h.ok(h.dsyncWrite(ino, fh, 0, words(5, 0, 4096)))
	b := meta.SessionBeat{Request: 2}
	g.Beat(&b)
	for _, p := range b.Pools {
		if p.Ask != 0 {
			t.Errorf("synced WRITEs asked for %d blocks of grant", p.Ask)
		}
	}
}

// A synced WRITE's trace has its sync's arrival before its answer, as an FSYNC's has.
func TestASyncedWriteIsTracedAsASync(t *testing.T) {
	var steps []trace.FileStep
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20, Trace: func(r trace.Record) {
		if s := trace.FileStep(r.Fields[2]); s == trace.FileSync || s == trace.FileSynced {
			steps = append(steps, s)
		}
	}})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.dsyncWrite(ino, fh, 0, words(4, 0, 4096)))
	if len(steps) != 2 || steps[0] != trace.FileSync || steps[1] != trace.FileSynced {
		t.Errorf("traced %v", steps)
	}
}

// The mounts' and the adoption's runs make synced writes, so that a daemon dies in and after them.
func TestTheMountsRunsMakeSyncedWrites(t *testing.T) {
	for _, adopting := range []bool{false, true} {
		for _, writeBack := range []bool{false, true} {
			writes, synced := 0, 0
			for seed := range uint64(2) {
				r := newFSRun(t, seed, plants{})
				r.adopting, r.writeBack = adopting, writeBack
				if err := r.run(); err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				for _, op := range r.hist.Ops() {
					if op.Input[0]&0xff == sim.FileWrite && op.Done && op.Output[0] == 0 {
						writes++
						synced += int(op.Output[3])
					}
				}
			}
			if synced*8 < writes {
				t.Errorf("adopting %t, writing back %t: %d of %d writes synced, want about a quarter", adopting, writeBack, synced, writes)
			}
		}
	}
}
