package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// cutting sends an open(2) with O_CREAT and O_TRUNC of f and answers it up to its cut's Txn.
func (h *mount) cutting(ino uint64) (r fuseproto.Request, u uint64, cut TxnSend) {
	h.t.Helper()
	r, u = h.openThere(oTrunc)
	for len(h.sent) == 0 || !truncates(h, ino)(h.sent[0].Txn) {
		h.answerNext()
	}
	return r, u, h.takeSent()[0]
}

// landed sends r and answers it up to its Txn, which lands; a stat comes before its answer.
func (h *mount) landed(ino uint64, r fuseproto.Request) uint64 {
	u := h.send(r)
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.take()
	h.answerTxn(txn)
	h.serve()
	return u
}

func linkOf(ino uint64) fuseproto.Request {
	return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
}

// Requests that take one fetch are answered latest-sent first, but a SETATTR of the size before them all: until
// its answer the kernel drops every other. That holds whether they take its fetch or it takes a later stat's.
func TestASetattrOfTheSizeIsAnsweredBeforeTheLaterStats(t *testing.T) {
	for _, resize := range []bool{true, false} {
		for _, overtaken := range []bool{true, false} {
			t.Run(fmt.Sprintf("of the size %v, takes a later stat's fetch %v", resize, overtaken), func(t *testing.T) {
				h, ino := closedFile(t)
				s := fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}
				if resize {
					s = fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 4096}
				}
				set := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: s})
				h.settleToTxn()
				stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
				h.answerTxn(h.takeSent()[0])
				h.serve()
				h.answerNext()
				if overtaken {
					stat = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
				}
				h.replies = nil
				h.settle()
				var order []uint64
				for _, b := range h.replies {
					if u := binary.LittleEndian.Uint64(b[8:]); u == set || u == stat {
						order = append(order, u)
					}
				}
				want := []uint64{stat, set}
				if resize {
					want = []uint64{set, stat}
				}
				if !slices.Equal(order, want) {
					t.Errorf("answered %v, want %v: the SETATTR is %d", order, want, set)
				}
			})
		}
	}
}

// The attributes a chmod or link reads again are too old once a later stat came after that read was served,
// as another node may have closed the file in between.
func TestAttributesReadAgainAreReadOnceMoreWhenALaterStatOvertakesThem(t *testing.T) {
	chmod := func(ino uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
	}
	for name, req := range map[string]func(uint64) fuseproto.Request{"chmod": chmod, "link": linkOf} {
		t.Run(name, func(t *testing.T) {
			h, ino := closedFile(t)
			u := h.landed(ino, req(ino))
			h.servedThen(ino, h.take(), func() { h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
			h.held = false
			h.settle()
			var a fuseproto.Attr
			if name == "link" {
				a = h.entry(u).Attr
			} else {
				_, _, a, _ = fuseproto.DecodeAttrOut(h.ok(u))
			}
			if a.Size != closedSize {
				t.Errorf("answered size %d beside a stat sent after a close of %d", a.Size, closedSize)
			}
		})
	}
}

// Nor are they an answer once the lease ran out and runs again: the mount holds the requests that came in the
// lapse, which may follow another node's close.
func TestAttributesReadAgainBeforeALapseAreNoAnswerAfterIt(t *testing.T) {
	h, ino := closedFile(t)
	u := h.landed(ino, linkOf(ino))
	h.servedThen(ino, h.take(), func() { h.m.left = 0 })
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	if h.answered(u) {
		t.Errorf("answered with size %d, read before the lapse and a close of %d", h.entry(u).Attr.Size, closedSize)
	}
}

// A CREATE with O_TRUNC that registers its open again is not answered in a lapse with what the registration read.
func TestACreateRegisteredAgainIsNotAnsweredInALapse(t *testing.T) {
	h, ino := closedFile(t)
	_, u, cut := h.cutting(ino)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	h.servedThen(ino, h.take(), func() { h.m.left = 0 })
	if h.answered(u) {
		t.Errorf("answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, closedSize)
	}
}

// One whose file's owner fails once more meanwhile still answers with what its last registration read.
func TestACreateRegisteredTwiceAgainShowsAnotherNodesClose(t *testing.T) {
	h, ino := closedFile(t)
	_, u, cut := h.cutting(ino)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	h.m.Reclaim(nil)
	h.closes(ino)
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.held = false
	h.settle()
	if e := h.entry(u); e.Attr.Size != closedSize {
		t.Errorf("answered size %d beside a stat sent after a close of %d", e.Attr.Size, closedSize)
	}
}

// One is answered though a READ of the file and a LOOKUP come in every round trip, and as the LOOKUP not yet
// answered may name the file, its attributes get no timeout.
func TestACreateRegisteredAgainIsAnsweredThoughReadsAndLookupsKeepComing(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	_, u, cut := h.cutting(ino)
	h.m.Reclaim(nil)
	h.answerTxn(cut)
	h.serve()
	for range 8 {
		reads := h.take()
		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
		h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("other")})
		for _, rd := range reads {
			h.answerRead(rd)
			h.serve()
		}
		if h.answered(u) {
			if e := h.entry(u); e.AttrValid != 0 || e.AttrValidNsec != 0 {
				t.Error("its attributes got a timeout beside a later LOOKUP")
			}
			return
		}
	}
	t.Fatal("no answer in 8 round trips")
}

// A CREATE with O_TRUNC resent after a restart, whose first send cut the file, shows another node's close from
// before a later stat, whether that close came before its registration was sent or after it was served.
func TestAResentCreateThatCutItsFileShowsAnotherNodesClose(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("registered before the close %v", registered), func(t *testing.T) {
			h, ino := closedFile(t)
			r, u, cut := h.cutting(ino)
			h.apply(cut.Txn)
			// Another node writes 5 bytes since, so the resent CREATE cuts again, and hears that it had.
			a := h.attr(ino)
			a.Size, a.Mtime, a.Ctime = 5, a.Mtime+1, a.Ctime+1
			h.setAttr(ino, a)
			h.reads, h.sent, h.openers = nil, nil, nil
			h.restart()
			r.Unique = u
			u = h.resend(r)
			for !slices.ContainsFunc(h.m.ops, func(o *op) bool { return o.step == stepReread && o.pending > 0 }) {
				h.answerNext()
			}
			for h.regs = nil; registered && len(h.regs) == 0; {
				h.answerNext()
			}
			h.servedThen(ino, h.take(), func() { h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
			h.held = false
			h.settle()
			if e := h.entry(u); e.Attr.Size != closedSize {
				t.Errorf("answered size %d beside a stat sent after a close of %d", e.Attr.Size, closedSize)
			}
		})
	}
}

// The kernel takes the answer to the truncate it sends after a failed direct write unchecked too, though no Txn
// goes out for it: beside a later stat it shows a close that came after its attributes were read.
func TestTheUndoingOfADirectWriteShowsAnotherNodesClose(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	undo := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: handleSize, Fh: fh, Size: 4096}})
	for len(h.openers) == 0 {
		h.answerNext()
	}
	h.closes(ino)
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Call: CallWrite}, &h.out)
	h.openers = h.openers[1:]
	h.serve()
	h.held = false
	h.settle()
	_, _, a, err := fuseproto.DecodeAttrOut(h.ok(undo))
	if err != nil || a.Size != closedSize {
		t.Errorf("the undoing was answered size %d, %v, after a close of %d", a.Size, err, closedSize)
	}
	h.ok(stat)
}

// making sends r, which makes f, and lands it in the store; heard has the daemon hear of that.
func (h *mount) making(r fuseproto.Request) (u, ino uint64, heard func()) {
	h.t.Helper()
	h.held = true
	u = h.send(r)
	o := h.m.ops[slices.IndexFunc(h.m.ops, func(o *op) bool { return o.req.Unique == u })]
	for h.settleToTxn(); !made(o); h.settleToTxn() {
		h.answerNext()
	}
	txn := h.takeSent()[0]
	landed := h.apply(txn.Txn)
	return u, o.child, func() {
		h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
		h.serve()
	}
}

// open(2) with O_CREAT, or mknod(2), makes f. Before this daemon hears that its Txn landed another node renames f to g,
// writes it and closes it, and a process here opens g: its LOOKUP is answered whole, with the closed size, and only then
// the call that made the file is. The kernel takes that answer unchecked, over the LOOKUP's, and places an O_APPEND
// write under no lock at the size it holds, so the answer shows the closed size too, and the append keeps the bytes.
func TestACallThatMadeItsFileShowsTheCloseALookupBrought(t *testing.T) {
	for name, req := range map[string]fuseproto.Request{
		"create": {Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1},
		"mknod":  {Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMount(t, Config{})
			d := h.mkdir(meta.RootInode, "d")
			u, ino, heard := h.making(req)
			other, theirs := h.another(), words(7, 0, 4096)
			other.ok(other.rename(meta.RootInode, "f", d, "g"))
			other.entry(other.lookup(d, "g"))
			fh := other.open(ino).Fh
			other.ok(other.write(ino, fh, 0, theirs))
			other.ok(other.sync(fuseproto.OpFlush, ino, fh))
			look := h.lookup(d, "g")
			h.settle()
			if e := h.entry(look); e.NodeID != ino || e.Attr.Size != 4096 {
				t.Fatalf("the open of g got %+v", e)
			}
			heard()
			h.settle()
			kernel := h.entry(u).Attr.Size
			if kernel != 4096 {
				t.Errorf("answered after the open of g with size %d, over the 4096 it was shown", kernel)
			}
			h.held = false
			g := h.open(ino).Fh
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: g, Offset: kernel, Size: 4, Data: []byte("more"), Flags: openAppend | 1}))
			h.ok(h.sync(fuseproto.OpFsync, ino, g))
			if got := other.read(ino, fh, 0, 4096); !bytes.Equal(got, theirs) {
				t.Error("an append here wrote over the bytes the other node closed")
			}
			if a := h.attr(ino); a.Size != 4100 {
				t.Errorf("the file has %d bytes after the append, not 4100", a.Size)
			}
		})
	}
}

// Another node renames a file, writes it and closes it while its maker's CREATE is being answered, and no process here looked at the new name. The
// CREATE answers with what the registration of its open read, so an append through its handle goes behind the other node's bytes.
func TestACreateShowsTheCloseItsRegistrationRead(t *testing.T) {
	h := newMount(t, Config{})
	u, ino, heard := h.making(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1})
	other := h.another()
	other.ok(other.rename(meta.RootInode, "f", meta.RootInode, "g"))
	other.entry(other.lookup(meta.RootInode, "g"))
	fh := other.open(ino).Fh
	other.ok(other.write(ino, fh, 0, pattern(4096)))
	other.ok(other.sync(fuseproto.OpFlush, ino, fh))
	heard()
	h.settle()
	if size := h.entry(u).Attr.Size; size != 4096 {
		t.Errorf("the create is answered with size %d after its open's registration read 4096", size)
	}
}

// mkdir(2) makes f, and before this daemon hears so another node moves it into d and makes a directory in it, which a stat here
// was shown. The answer to the mkdir shows it too, and the directory is still taken for one in d.
func TestAMkdirShowsWhatALookupBroughtOfItsDirectory(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	u, ino, heard := h.making(fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o755})
	other := h.another()
	other.ok(other.rename(meta.RootInode, "f", d, "g"))
	other.mkdir(ino, "x")
	look := h.lookup(d, "g")
	h.settle()
	want := h.entry(look).Attr
	heard()
	h.settle()
	if got := h.entry(u).Attr; got != want || got.Nlink != 3 {
		t.Errorf("the mkdir is answered %+v after a stat showed %+v", got, want)
	}
	if p := h.m.node(ino).parent; p != d {
		t.Errorf("the directory's parent is taken for %#x, not %#x", p, d)
	}
}

// The mount's last other handle of f is closed while an open(2) with O_CREAT and O_TRUNC of it reads the attributes again:
// the owner still counts the mount's open, which the CREATE is about to hand out.
func TestACreateThatReadsItsAttributesAgainKeepsItsOpen(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.sync(fuseproto.OpFlush, ino, fh))
	h.held, h.regs = true, nil
	_, u, cut := h.cutting(ino)
	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	again := h.take()
	h.answerTxn(cut)
	h.serve()
	again = append(again, h.take()...)
	h.release(ino, fh)
	h.settle()
	h.reads = append(h.reads, again...)
	h.settle()
	h.ok(u)
	if slices.ContainsFunc(h.regs, func(rd Read) bool { return rd.Reg == meta.RegRelease }) {
		t.Error("the mount's open was deregistered while the CREATE's handle is open")
	}
}

// A chmod or link lands beside a stat, so the daemon reads the attributes again; meanwhile another node closes the file and
// a process here opens it, which shows the daemon the closed size. The second read then fails: the call is answered with
// that size, not with the one it left. The kernel takes it unchecked, and an O_APPEND write would go to the older one.
func TestAChangeWhoseSecondReadFailsShowsTheCloseAnOpenBrought(t *testing.T) {
	for name, req := range map[string]func(uint64) fuseproto.Request{
		"chmod": func(ino uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
		},
		"link": linkOf,
	} {
		t.Run(name, func(t *testing.T) {
			h, ino := closedFile(t)
			u := h.landed(ino, req(ino))
			again := h.take()
			h.closes(ino)
			open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
			h.settle()
			h.ok(open)
			for _, rd := range again {
				h.m.ReadFailed(&h.ctx, rd.Token, &h.out)
			}
			h.serve()
			h.settle()
			var a fuseproto.Attr
			if name == "link" {
				a = h.entry(u).Attr
			} else {
				_, _, a, _ = fuseproto.DecodeAttrOut(h.ok(u))
			}
			if a.Size != closedSize {
				t.Errorf("answered size %d after an open that read the %d another node closed", a.Size, closedSize)
			}
		})
	}
}
