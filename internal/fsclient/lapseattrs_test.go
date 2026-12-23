package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A read called after the node's lease ran out sees another node's close before it, though the
// daemon has in hand an attribute request whose fetch was served before that close:
//   - a process reads f, 4096 bytes, and keeps it open; once the kernel's timeout ran out another
//     process opens or stats f, and the fetch reads the size, 4096;
//   - the node's lease runs out, and another node writes 8192 bytes over f and closes it;
//   - the first process reads f again: the kernel sends a GETATTR, which the mount holds;
//   - the fetch's answer comes, then the lease runs again and the mount serves the GETATTR.
//
// An answer of size 4096 written meanwhile would land after the GETATTR was sent, so the kernel
// would drop the GETATTR's answer and end the read at the old size.
func TestAReadAfterALapseSeesACloseThoughAnOlderFetchIsAnsweredInIt(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(k *sim.Mount, q *sim.Process)
	}{
		{"an open's LOOKUP", func(k *sim.Mount, _ *sim.Process) { k.Process(2).Open("f", 0) }},
		{"a stat's GETATTR", func(_ *sim.Mount, q *sim.Process) { q.Stat() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, 2*sim.PageSize)
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, old))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
			h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
			var now core.Tick
			k := sim.NewMount(func() core.Tick { return now }, sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16))
			h.m.left = meta.SessionLease
			h.kernel(k, -1)
			p, q := k.Process(0), k.Process(1)
			for _, pr := range []*sim.Process{p, q} {
				pr.Open("f", 0)
				h.kernel(k, -1)
			}
			p.Read(0, len(fresh))
			h.kernel(k, -1)
			if p.Busy() || !bytes.Equal(p.Data, old) {
				t.Fatalf("the first read gave %d bytes, busy %v", len(p.Data), p.Busy())
			}

			now = 2 * cacheTime
			h.held = true
			c.ask(k, q)
			h.kernel(k, 1)
			for waits, _ := attrWait(h.m.ops[0]); waits == 0; waits, _ = attrWait(h.m.ops[0]) {
				for _, rd := range h.take() {
					h.answerRead(rd)
				}
				h.serve()
			}
			rds := h.take()
			served := make([][]meta.KV, len(rds))
			for i, rd := range rds {
				served[i] = h.scanNow(rd)
			}

			h.m.left = 0
			h.data[ino] = fresh
			a := h.attr(ino)
			a.Size, a.Mtime = uint64(len(fresh)), a.Mtime+1e9
			h.setAttr(ino, a)
			p.Read(0, len(fresh))
			getattr, ok := k.Read()
			if !ok {
				t.Fatal("the read after the timeout sent no GETATTR")
			}
			h.held = false
			for i, rd := range rds {
				h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
			}
			h.serve()
			h.deliver(k)

			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			h.deliver(k)
			h.frame(k, getattr)
			h.kernel(k, -1)
			if p.Busy() || p.Errno != 0 || !bytes.Equal(p.Data, fresh) {
				t.Fatalf("the read returned %d bytes, errno %d, busy %v, not the %d the other node closed before it", len(p.Data), p.Errno, p.Busy(), len(fresh))
			}
		})
	}
}

// An answer held in a lapse waits for the lease alone. Its mount answers a drain meanwhile, and when
// its session was fenced the next one ends each: an open's LOOKUP and a stat's GETATTR with the
// attributes of now, and a GETATTR through a handle of the fenced session with EIO.
func TestAnAttributeAnswerHeldInALapseEndsWithTheNextSession(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.held = true
	look := h.lookup(meta.RootInode, "f")
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	read := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino, OpFlags: fuseproto.GetattrFh, Fh: fh})
	h.replies = nil
	h.m.left = 0
	h.settle()
	if len(h.replies) != 0 || h.m.Pending() != 3 {
		t.Fatalf("in the lapse the mount answered %d requests, %d left in hand", len(h.replies), h.m.Pending())
	}
	h.regs = nil
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.settle()
	h.wantRegs(meta.RegDrained)

	a := h.attr(ino)
	a.Size, a.Mtime = 8192, a.Mtime+1e9
	h.setAttr(ino, a)
	h.m.SetSession(8, &h.out)
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.held = false
	h.settle()
	if e := h.entry(look); e.Attr.Size != 8192 {
		t.Errorf("the open's LOOKUP gave size %d, want 8192", e.Attr.Size)
	}
	if _, _, a, err := fuseproto.DecodeAttrOut(h.ok(stat)); err != nil || a.Size != 8192 {
		t.Errorf("the stat gave size %d, %v, want 8192", a.Size, err)
	}
	h.errno(read, EIO)
	if h.m.Pending() != 0 {
		t.Errorf("%d requests still in hand", h.m.Pending())
	}
}

// closedSize is the size of f once another node closed it (closes).
const closedSize = 8192

func (h *mount) answered(u uint64) bool {
	return slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u })
}

// closedFile is a mount whose root holds f, 4096 bytes, closed, and which answers only what the test does.
func closedFile(t *testing.T) (*mount, uint64) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.regs, h.held = nil, true
	return h, ino
}

// closes stores another node's close of closedSize bytes.
func (h *mount) closes(ino uint64) {
	a := h.attr(ino)
	a.Size, a.Mtime, a.Ctime = closedSize, a.Mtime+1e9, a.Ctime+1e9
	h.setAttr(ino, a)
}

// answerNext answers the machine's oldest question to its opener, the store or the owner.
func (h *mount) answerNext() {
	h.t.Helper()
	switch {
	case len(h.openers) > 0:
		tok := h.openers[0].Token
		h.openers = h.openers[1:]
		h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
	case len(h.sent) > 0:
		s := h.sent[0]
		h.sent = h.sent[1:]
		h.answerTxn(s)
	case len(h.reads) > 0:
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
	default:
		h.t.Fatal("the machine waits for no answer")
	}
	h.serve()
}

// openThere sends an open(2) with O_CREAT and flags of f, which the kernel holds as absent.
func (h *mount) openThere(flags uint32) (fuseproto.Request, uint64) {
	r := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: flags | 1}
	return r, h.send(r)
}

// servedThen has the owner serve reads, then another node close f, then between run, before the machine
// hears what was served.
func (h *mount) servedThen(ino uint64, reads []Read, between func()) {
	served := make([][]meta.KV, len(reads))
	for i, rd := range reads {
		served[i] = h.scanNow(rd)
	}
	h.closes(ino)
	between()
	for i, rd := range reads {
		h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
	}
	h.serve()
}

// The same for a read called beside an open(2) with O_CREAT of f, which the kernel held as absent: the lapse
// comes while its registration, which reads the attributes, or the question for its opener is out.
func TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse(t *testing.T) {
	for _, asking := range []bool{false, true} {
		t.Run(fmt.Sprintf("its opener asked for %v", asking), func(t *testing.T) {
			h, ino := closedFile(t)
			_, u := h.openThere(0)
			for len(h.regs) == 0 && !slices.ContainsFunc(h.reads, func(rd Read) bool { return rd.Reg == meta.RegOpen }) {
				h.answerNext()
			}
			for asking && len(h.openers) == 0 {
				h.answerNext()
			}
			h.servedThen(ino, h.take(), func() { h.m.left = 0 })
			if len(h.openers) > 0 {
				h.answerNext()
			}
			if h.answered(u) {
				t.Fatalf("answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, closedSize)
			}
			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			h.held = false
			for len(h.openers) > 0 {
				h.answerNext()
			}
			h.settle()
			if e := h.entry(u); e.Attr.Size != closedSize {
				t.Errorf("answered size %d once the lease ran again, after a close of %d", e.Attr.Size, closedSize)
			}
		})
	}
}
