package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A chmod whose Txn landed is held in a lapse with the file still taken, so a drain gets no answer until the lease runs.
func TestReviewADrainIsAnsweredWhileAChmodIsHeldInALapse(t *testing.T) {
	h, ino := closedFile(t)
	h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}})
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.m.left = 0
	h.answerTxn(txn)
	h.serve()
	h.settle()
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.settle()
	h.wantRegs(meta.RegDrained)
}

// The first handle's fsync is told of the loss, and the daemon restarts before the second's: the first is not told again.
func TestReviewAToldHandleIsNotToldAgainAfterAnotherCrash(t *testing.T) {
	for _, freed := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		other := h.open(ino).Fh
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		if freed {
			h.free(ino)
		}
		sync := func(at uint64) int32 {
			e, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: at}))
			return e
		}
		var got []int32
		if !freed {
			h.crash()
		}
		got = append(got, sync(fh))
		h.crash()
		got = append(got, sync(other), sync(fh), sync(other))
		if got[2] != 0 {
			t.Errorf("freed %v: fsync of the told handle %v", freed, got)
		}
	}
}

// The mount counts a freed file's loss once, though its log took the first count meanwhile.
func TestReviewAFreedFilesLossIsCountedOnce(t *testing.T) {
	for _, gone := range []bool{false, true} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		other := h.openAs(ino, 1).Fh
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		h.free(ino)
		if gone {
			h.connectionGone()
		} else {
			for _, at := range []uint64{fh, other} {
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: at, Flags: 1}))
				h.m.losses = h.m.losses[:0]
			}
		}
		if h.m.lostFiles != 1 {
			t.Errorf("counted %d", h.m.lostFiles)
		}
	}
}

// Reads of a freed file fail from the commit that found it gone until each handle's own fsync, in the daemon that took the
// writes and in a successor, and every handle hears of the loss once.
func TestReviewReadsOfAFreedFileFailUntilEachHandleIsTold(t *testing.T) {
	for _, c := range []struct {
		name          string
		inside, crash bool
	}{{"same daemon", false, false}, {"successor, writes past the size", false, true}, {"successor, writes inside the size", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			other := h.openAs(ino, rdonly).Fh
			h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
			if c.inside {
				h.ok(h.datasync(ino, fh))
				h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
			}
			h.free(ino)
			if c.crash {
				h.crash()
			}
			sync := func(at uint64) int32 {
				e, _ := h.reply(h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: at}))
				return e
			}
			first := sync(fh)
			between := h.readErrno(ino, other)
			second, third, fourth := sync(other), sync(fh), sync(other)
			if first != int32(EIO) || between != EIO || second != int32(EIO) || third != 0 || fourth != 0 {
				t.Errorf("%d, a read %d, then %d, %d, %d: want 5, 5, 5, 0, 0", first, between, second, third, fourth)
			}
		})
	}
}

// open(2) with O_CREAT makes f; before the kernel has its answer another node renames f, writes it and closes it, and a
// process here opens it by its new name. The CREATE's answer is taken unchecked and drops the LOOKUP's.
func TestReviewACreateThatMadeItsFileHidesNoCloseFromALaterOpen(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1})
	for !slices.ContainsFunc(h.reads, func(rd Read) bool { return rd.Reg == meta.RegOpen }) {
		h.answerNext()
	}
	reg := h.take()
	ino := h.m.ops[0].child
	other := h.another()
	other.held = false
	other.ok(other.rename(meta.RootInode, "f", d, "g"))
	h.closes(ino)
	look := h.lookup(d, "g")
	for attr, _ := attrWait(h.m.ops[len(h.m.ops)-1]); attr == 0; attr, _ = attrWait(h.m.ops[len(h.m.ops)-1]) {
		h.answerNext()
	}
	out := h.take()
	for _, rd := range reg {
		h.answerRead(rd)
	}
	h.serve()
	if !h.answered(u) || h.answered(look) {
		t.Fatal("not the order wanted", h.answered(u), h.answered(look))
	}
	if e := h.entry(u); e.Attr.Size != closedSize && (e.AttrValid != 0 || e.AttrValidNsec != 0) {
		t.Errorf("answered size %d for %d s beside a LOOKUP sent after a close of %d", e.Attr.Size, e.AttrValid, closedSize)
	}
	h.reads = append(h.reads, out...)
}
