package fsclient

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const reviewSize = 8192

func (h *mount) answered(u uint64) bool {
	return slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u })
}

// reviewFile is a mount holding f, 4096 bytes, closed.
func reviewFile(t testing.TB) (*mount, uint64) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.regs = nil
	return h, ino
}

// closes stores another node's close of 8192 bytes.
func (h *mount) closes(ino uint64) {
	a := h.attr(ino)
	a.Size, a.Mtime, a.Ctime = reviewSize, a.Mtime+1e9, a.Ctime+1e9
	h.setAttr(ino, a)
}

// openThere sends an open(2) with O_CREAT and flags of f, there already, as far as its opener's
// credentials, and its cut's Txn with O_TRUNC.
func (h *mount) openThere(flags uint32) (u uint64, cut TxnSend) {
	h.t.Helper()
	h.held = true
	u = h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: flags | 1})
	h.settleToTxn()
	h.answerTxn(h.takeSent()[0])
	h.serve()
	if flags&oTrunc == 0 {
		return u, cut
	}
	h.settleToTxn()
	h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
	h.serve()
	h.settleToTxn()
	return u, h.takeSent()[0]
}

// The rule of issue #477 for an open(2) with O_CREAT of a file already there: the kernel takes a CREATE's
// attributes unchecked, so one answered in a lapse with a fetch from before another node's close makes it
// drop the answer to the GETATTR of a read called since, which the mount holds.
func TestReviewACreateOfAFileThereIsNotAnsweredInALapse(t *testing.T) {
	h, ino := reviewFile(t)
	u, _ := h.openThere(0)
	for len(h.openers) == 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	h.m.left = 0
	h.closes(ino)
	h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
	h.serve()
	if h.answered(u) {
		t.Errorf("the CREATE was answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, reviewSize)
	}
}

// The same with the fetch out as the lease ends, the wider window.
func TestReviewACreateWhoseFetchIsAnsweredInALapseIsNotAnswered(t *testing.T) {
	h, ino := reviewFile(t)
	u, _ := h.openThere(0)
	for len(h.reads) > 0 && h.reads[0].Reg == meta.RegNone {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
	rd := h.take()[0]
	served := h.scanNow(rd)
	h.closes(ino)
	h.m.left = 0
	h.m.ReadDone(&h.ctx, rd.Token, served, &h.out)
	h.serve()
	if len(h.openers) > 0 {
		h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
		h.serve()
	}
	if h.answered(u) {
		t.Errorf("the CREATE was answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, reviewSize)
	}
}

// And for a CREATE with O_TRUNC registered again after its owner failed, whose registration is answered in
// a lapse.
func TestReviewACreateRegisteredAgainIsNotAnsweredInALapse(t *testing.T) {
	h, ino := reviewFile(t)
	u, cut := h.openThere(oTrunc)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	rd := h.take()[0]
	if rd.Reg != meta.RegOpen {
		t.Fatalf("the read is no registration: %+v", rd)
	}
	served := h.scanNow(rd)
	h.closes(ino)
	h.m.left = 0
	h.m.ReadDone(&h.ctx, rd.Token, served, &h.out)
	h.serve()
	if h.answered(u) {
		t.Errorf("the CREATE was answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, reviewSize)
	}
}

// A CREATE with O_TRUNC the kernel resent after a restart, whose first send cut the file, is answered from
// its registration beside a later stat, though another node closed since that registration was served.
func TestReviewAResentCreateShowsAnotherNodesClose(t *testing.T) {
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprintf("after its registration was sent %v", last), func(t *testing.T) { resentCreate(t, last) })
	}
}

func resentCreate(t *testing.T, last bool) {
	h, ino := reviewFile(t)
	u, cut := h.openThere(oTrunc)
	h.apply(cut.Txn)
	a := h.attr(ino)
	a.Size, a.Mtime, a.Ctime = 5, a.Mtime+1, a.Ctime+1
	h.setAttr(ino, a)
	h.reads, h.sent, h.openers = nil, nil, nil
	h.restart()
	r := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1, Unique: u}
	u = h.resend(r)
	replayed := func() bool {
		return slices.ContainsFunc(h.m.ops, func(o *op) bool { return o.step == stepReread && o.pending > 0 })
	}
	for i := 0; !replayed(); i++ {
		if i > 100 || h.answered(u) {
			t.Fatal("the CREATE read nothing after its cut's replay")
		}
		switch {
		case len(h.openers) > 0:
			tok := h.openers[0].Token
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
		case len(h.sent) > 0:
			h.answerTxn(h.takeSent()[0])
		case len(h.reads) > 0:
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		}
		h.serve()
	}
	if last {
		for h.regs = nil; len(h.regs) == 0; h.serve() {
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		}
	}
	rds := h.take()
	served := make([][]meta.KV, len(rds))
	for i, rd := range rds {
		served[i] = h.scanNow(rd)
	}
	h.closes(ino)
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	for i, rd := range rds {
		h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
	}
	h.held = false
	h.settle()
	h.ok(stat)
	if e := h.entry(u); e.Attr.Size != reviewSize {
		t.Errorf("the CREATE beside a later stat showed size %d, a timeout %v, after a close of %d", e.Attr.Size, e.AttrValid != 0 || e.AttrValidNsec != 0, reviewSize)
	}
}

// A CREATE with O_TRUNC registered again waits while reads of the file keep coming, one each round trip.
func TestReviewACreateRegisteredAgainIsAnsweredThoughReadsKeepComing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	u, cut := h.openThere(oTrunc)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	h.regs = nil
	const rounds = 200
	for range rounds {
		reads := h.take()
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
		for _, rd := range reads {
			h.answerRead(rd)
			h.serve()
		}
		if h.answered(u) {
			return
		}
	}
	t.Errorf("no answer in %d round trips, %d registrations sent, and the file is held: busy %v", rounds, len(h.regs), h.m.node(ino).busy != nil)
}

// A LINK whose second read fails gives the attributes held, from before another node's close, for how long?
func TestReviewALinkWhoseSecondReadFailsGivesNoTimeout(t *testing.T) {
	h, ino := reviewFile(t)
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")})
	h.settleToTxn()
	txn := h.takeSent()[0]
	landed := h.apply(txn.Txn)
	h.closes(ino)
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.take()
	h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
	h.serve()
	h.m.ReadFailed(&h.ctx, h.take()[0].Token, &h.out)
	h.serve()
	if e := h.entry(u); e.Attr.Size != reviewSize && (e.AttrValid != 0 || e.AttrValidNsec != 0) {
		t.Errorf("the LINK gave the old size %d for %d s, though a later stat's answer is dropped", e.Attr.Size, e.AttrValid)
	}
}

// A LINK read again beside a close's commit on its own node holds the later of the two, whichever answer comes last.
func TestReviewALinksSecondReadKeepsTheNodesOwnCommit(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")})
	h.settleToTxn()
	txn := h.takeSent()[0]
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.take()
	h.answerTxn(txn)
	h.serve()
	rd := h.take()[0]
	served := h.scanNow(rd)
	h.held = false
	h.ok(h.write(ino, fh, 4096, words(2, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.m.ReadDone(&h.ctx, rd.Token, served, &h.out)
	h.serve()
	_ = stat
	if e := h.entry(u); e.Attr.Size != reviewSize || e.Attr.Nlink != 2 {
		t.Errorf("the LINK answered %+v", e.Attr)
	}
	if n := h.m.node(ino); n.attr != h.attr(ino) {
		t.Errorf("the mount holds %+v, stored is %+v", n.attr, h.attr(ino))
	}
}

// A chmod in its second read or parked in a lapse, as its session ends: through a path it succeeds, and
// through a handle of the fenced session it fails EIO though it was stored. A held file goes on.
func TestReviewAChmodHeldOverAFence(t *testing.T) {
	for _, fh := range []bool{false, true} {
		for _, parked := range []bool{false, true} {
			t.Run(fmt.Sprintf("through a handle %v, its read answered in the lapse %v", fh, parked), func(t *testing.T) {
				h := newMount(t, Config{})
				ino, handle := h.create(meta.RootInode, "f")
				h.held = true
				rq := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
				if fh {
					rq.Setattr.Valid |= fuseproto.AttrFh
					rq.Setattr.Fh = handle
				}
				u := h.send(rq)
				h.settleToTxn()
				h.m.left = 0
				h.answerTxn(h.takeSent()[0])
				h.serve()
				if parked {
					h.settle()
				}
				if h.answered(u) {
					t.Fatal("answered in the lapse")
				}
				h.regs = nil
				h.m.Drain(&h.ctx, h.ask(ino), &h.out)
				h.serve()
				if parked {
					h.settle()
				}
				t.Logf("a drain asked in the lapse was answered: %v", len(h.regs) > 0)
				h.m.SetSession(8, &h.out)
				h.m.left = meta.SessionLease
				h.m.Leased(&h.ctx, &h.out)
				h.serve()
				h.held = false
				h.settle()
				errno, _ := h.reply(u)
				t.Logf("the chmod answered errno %d, stored mode %o", errno, h.attr(ino).Mode&0o777)
				if !fh && errno != 0 {
					t.Errorf("the chmod by path failed with errno %d", errno)
				}
				if n := h.m.Pending(); n != 0 {
					t.Errorf("%d requests still in hand", n)
				}
			})
		}
	}
}

// How many round trips a chmod's answer takes while n processes stat its file, one new stat each round trip.
func TestReviewRoundTripsOfAChmodBesideStats(t *testing.T) {
	for _, n := range []int{0, 1, 3, 30, 300} {
		h, ino := reviewFile(t)
		h.held = true
		u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}})
		h.settleToTxn()
		txn := h.takeSent()[0]
		stats := make([]uint64, n)
		next := 0
		more := func() {
			for range n {
				i := next % n
				next++
				if stats[i] == 0 || h.answered(stats[i]) {
					stats[i] = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
					return
				}
			}
		}
		more()
		h.answerTxn(txn)
		h.serve()
		rounds, reads := 0, 0
		for ; !h.answered(u); rounds++ {
			if rounds > 5000 {
				t.Fatalf("%d processes: no answer in %d round trips", n, rounds)
			}
			rds := h.take()
			reads += len(rds)
			more()
			for _, rd := range rds {
				h.answerRead(rd)
				h.serve()
			}
		}
		t.Logf("%d processes: answered after %d more round trips", n, rounds)
	}
}

// A second read overtaken by a later stat is no answer either: another node closes after that read was
// served and before the later stat.
func TestReviewASecondReadOvertakenGoesAgain(t *testing.T) {
	for _, op := range []string{"chmod", "link"} {
		h, ino := reviewFile(t)
		h.held = true
		rq := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
		if op == "link" {
			rq = fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
		}
		u := h.send(rq)
		h.settleToTxn()
		txn := h.takeSent()[0]
		h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		first := h.take()
		h.answerTxn(txn)
		h.serve()
		second := h.take()[0]
		served := h.scanNow(second)
		h.closes(ino)
		later := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		h.m.ReadDone(&h.ctx, second.Token, served, &h.out)
		h.serve()
		h.reads = append(h.reads, first...)
		h.held = false
		h.settle()
		h.ok(later)
		var a fuseproto.Attr
		if op == "link" {
			a = h.entry(u).Attr
		} else {
			_, _, a, _ = fuseproto.DecodeAttrOut(h.ok(u))
		}
		if a.Size != reviewSize {
			t.Errorf("the %s answered size %d beside a stat sent after a close of %d", op, a.Size, reviewSize)
		}
	}
}

// A second read out as the lease lapses and served before another node's close is no answer once the lease
// runs again, though no request but those the mount holds came since.
func TestReviewASecondReadFromBeforeALapseGoesAgain(t *testing.T) {
	h, ino := reviewFile(t)
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")})
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.take()
	h.answerTxn(txn)
	h.serve()
	second := h.take()[0]
	served := h.scanNow(second)
	h.m.left = 0
	h.closes(ino)
	h.m.ReadDone(&h.ctx, second.Token, served, &h.out)
	h.serve()
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	if h.answered(u) {
		t.Errorf("answered with size %d before the held requests are read, after a close of %d", h.entry(u).Attr.Size, reviewSize)
	}
}
