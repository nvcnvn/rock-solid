package fsclient

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// commitsOf counts the Txns sent since the first from that commit ino, a raise of its allocation left out.
func (h *mount) commitsOf(from int) int { return len(h.txns) - from }

// answerEach lands the chunk writes in hand one by one, then answers the oldest Txn, until nothing is left:
// a device that lands what came together before it answers the metadata.
func (h *mount) answerEach() {
	for i := 0; i < 1000 && h.m.Pending() > 0; i++ {
		h.landChunks()
		if len(h.reads) > 0 {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		} else if len(h.sent) > 0 {
			s := h.sent[0]
			h.sent = h.sent[1:]
			h.answerTxn(s)
		}
		h.serve()
	}
}

// How many Txns n synced WRITEs sent together cost, and a call's WRITEs with the FSYNC after them.
func TestReview452SyncedWritesInHandShareCommits(t *testing.T) {
	for _, n := range []int{1, 4, 16, 64} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 256<<10)))
		h.ok(h.datasync(ino, fh))
		h.held = true
		from := len(h.txns)
		var us []uint64
		for i := range n {
			us = append(us, h.dsyncWrite(ino, fh, uint64(i)*4096, words(uint64(i+1), int64(i)*4096, 4096)))
		}
		h.answerEach()
		h.held = false
		for _, u := range us {
			h.ok(u)
		}
		got := h.commitsOf(from)
		h.ok(h.datasync(ino, fh))
		if h.commitsOf(from) != got {
			t.Errorf("the FSYNC after %d synced WRITEs committed again", n)
		}
		t.Logf("%d synced WRITEs in hand: %d Txns", n, got)
		if got > 2 {
			t.Errorf("%d synced WRITEs in hand cost %d Txns", n, got)
		}
	}
}

// A synced WRITE whose commit fails for good answers EIO; its bytes stay counted, so the next fsync commits
// them and answers 0, and a crash in between is no loss.
func TestReview452ACommitThatFails(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, make([]byte, 4096)))
	h.ok(h.datasync(ino, fh))
	h.held = true
	u := h.dsyncWrite(ino, fh, 4096, words(2, 4096, 4096))
	h.landChunks()
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns in hand", len(h.sent))
	}
	s := h.sent[0]
	h.sent, h.held = nil, false
	h.m.TxnDone(&h.ctx, s.Token, nil, errors.New("refused"), &h.out)
	h.serve()
	errno, _ := h.reply(u)
	lost := h.m.Handles(nil)[0].Lost
	next, _ := h.reply(h.datasync(ino, fh))
	t.Logf("the WRITE answered %d, a crash then: lost %t; the next fdatasync %d, size %d", errno, lost, next, h.attr(ino).Size)
	if errno != int32(EIO) || lost || next != 0 || h.attr(ino).Size != 8192 {
		t.Error("not so")
	}
}

// A call past the end whose first WRITE fails and whose later one landed and committed: the kernel's undoing
// leaves the file longer, with zeros in it where the failed part was. Without O_DSYNC it leaves nothing.
func TestReview452AFailedSyncedCallsHole(t *testing.T) {
	for _, dsync := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, pieceLen)))
		h.ok(h.datasync(ino, fh))
		rs := pieces(ino, fh, pieceLen, words(2, 0, 2*pieceLen))
		for i := range rs {
			rs[i].Flags &^= openAppend
			if dsync {
				rs[i].Flags |= openDsync
			}
		}
		h.failDirect(rs, 0, 1)
		errno, _ := h.cut(ino, fh, pieceLen, CallWrite)
		size := shown(h.m.nodes[ino]).Size
		zeros := size > pieceLen && bytes.Equal(h.data[ino][pieceLen:2*pieceLen], make([]byte, pieceLen))
		t.Logf("O_DSYNC %t: the kernel's truncate answered %d; the file has %d bytes, was %d; zeros in it %t", dsync, errno, size, pieceLen, zeros)
	}
}

// A synced WRITE beside a plain one's buffered bytes whose flush fails: the WRITE answers for itself, and
// the handle hears of the loss at its fsync.
func TestReview452ASyncedWriteOverABufferTheDevicesRefuse(t *testing.T) {
	for _, late := range []bool{false, true} {
		h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, make([]byte, 16384)))
		h.ok(h.datasync(ino, fh))
		var plain, u uint64
		if !late {
			plain = h.write(ino, fh, 0, words(3, 0, 4096))
		}
		h.held = true
		u = h.dsyncWrite(ino, fh, 8192, words(4, 8192, 4096))
		if late {
			plain = h.write(ino, fh, 0, words(3, 0, 4096))
		}
		for i := 0; i < 50 && h.m.Pending() > 0; i++ {
			for len(h.chunks) > 0 {
				c := h.chunks[0]
				h.chunks = h.chunks[1:]
				if c.Granted {
					h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
				} else {
					h.answerChunk(c)
				}
				h.serve()
			}
			h.settle()
		}
		h.held = false
		h.ok(plain)
		errno, _ := h.reply(u)
		stored := bytes.Equal(h.data[ino][8192:12288], words(4, 8192, 4096))
		next, _ := h.reply(h.datasync(ino, fh))
		again, _ := h.reply(h.datasync(ino, fh))
		if errno != 0 || !stored || next != int32(ENOSPC) || again != 0 {
			t.Errorf("late %t: the synced WRITE answered %d, stored %t, then fdatasync %d and %d", late, errno, stored, next, again)
		}
	}
}

// A copy_file_range into a file opened with O_DSYNC, whose flag the OPEN carried, stays in the buffer.
func TestReview452ACopyIntoASyncedFileIsNotCommitted(t *testing.T) {
	h := newMount(t, Config{Grants: granted(0, 8), WriteBack: 1 << 20})
	src, sfh := h.create(meta.RootInode, "src")
	h.ok(h.write(src, sfh, 0, words(5, 0, 4096)))
	h.ok(h.datasync(src, sfh))
	dst, _ := h.create(meta.RootInode, "dst")
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: dst, Flags: 2 | openDsync}))
	o, _ := fuseproto.DecodeOpen(b)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCopyFileRange, NodeID: src, Fh: sfh, OutNodeID: dst, OutFh: o.Fh, Length: 4096}))
	t.Logf("answered; the committed size is %d of 4096", h.attr(dst).Size)
}

// Each way a node's claim on plain writes ends short of a commit ends their mark as answered too: a synced
// WRITE in hand when the daemon then dies was never answered, so no handle lost one. Undoing the matching
// line that lowers node.acked (lower, drain, setattr) fails its case, and no other test of the package.
func TestReview452WhatEndsAClaimEndsItsMark(t *testing.T) {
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
// after it, whose caller can't be told, answers EIO and cuts nothing. Undoing o.write in Machine.fail
// fails this, and no other test of the package.
func TestReview452AFailedCommitMarksTheDirectWriteFailed(t *testing.T) {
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
	if !h.m.nodes[ino].failed {
		t.Error("the node does not know that a direct write failed")
	}
	h.m.nodes[ino].told = 8192
	if errno, size := h.cut(ino, fh, 4096, CallUnknown); errno != int32(EIO) {
		t.Errorf("the truncate answered %d, size %d", errno, size)
	}
}

// A READ that waits for a synced WRITE's bytes is sent once they landed, not once they are committed.
func TestReview452AReadDoesNotWaitForTheCommit(t *testing.T) {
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
func TestReview452ASyncedWriteAsksForNoGrant(t *testing.T) {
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
func TestReview452ASyncedWriteIsTracedAsASync(t *testing.T) {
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

// The mounts' runs make synced writes, as the comment in runProc.next says a quarter are. They make none:
// a file is at most 12 KiB, so no write starts on a page whose number is 3 modulo 4.
func TestReview452TheMountsRunMakesSyncedWrites(t *testing.T) {
	for _, writeBack := range []bool{false, true} {
		writes, synced := 0, 0
		for seed := range uint64(2) {
			r := newFSRun(t, seed, plants{})
			r.writeBack = writeBack
			if err := r.run(); err != nil {
				t.Fatal(err)
			}
			for _, op := range r.hist.Ops() {
				if op.Input[0]&0xff == sim.FileWrite && op.Done && op.Output[0] == 0 {
					writes++
					synced += int(op.Output[3])
				}
			}
		}
		t.Logf("write-back %t: %d writes, %d synced", writeBack, writes, synced)
		if synced == 0 {
			t.Errorf("write-back %t: none of %d writes synced", writeBack, writes)
		}
	}
}
